package iscp_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	. "github.com/aptpod/iscp-go/iscp"
	"github.com/aptpod/iscp-go/message"
	"github.com/aptpod/iscp-go/transport"
)

// TestUpstream_ResumeResendsInSequenceOrder は、Reliable の resume で、Ack を
// 受け取っていない chunk が sequence number の昇順で再送され、resume の後に
// flush した chunk がその後に続くことを検証する。
//
// オラクル: 新しい接続でサーバーが読む chunk の sequence number が 1, 2, 3, ...
// と続くこと。再送を map の順で 1 件ずつ Ack を待って書いていた修正前は、
// 再送の順序が入れ替わり FAIL する。
func TestUpstream_ResumeResendsInSequenceOrder(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	ctx := context.Background()

	const numUnacked = 20

	ds := []*dialer{newDialer(transport.NegotiationParams{}), newDialer(transport.NegotiationParams{})}
	registerTestTransport(t, ds)

	firstConnRead := make(chan struct{})
	d0Done := make(chan struct{})
	go func() {
		defer close(d0Done)
		d := ds[0]
		mockConnectRequest(t, d.srv)
		openReq := mustReadIgnorePingPong(t, d.srv).(*message.UpstreamOpenRequest)
		mustWrite(t, d.srv, &message.UpstreamOpenResponse{
			RequestID:             openReq.RequestID,
			AssignedStreamID:      uuid.MustParse("11111111-1111-1111-1111-111111111111"),
			AssignedStreamIDAlias: 1,
			ResultCode:            message.ResultCodeSucceeded,
			ResultString:          "OK",
			DataIDAliases:         map[uint32]*message.DataID{},
		})
		// 読むが Ack は返さない。すべて resume で再送の対象になる。
		for range numUnacked {
			mustReadIgnorePingPong(t, d.srv)
		}
		close(firstConnRead)
	}()

	gotSeqs := make(chan []uint32, 1)
	d1Done := make(chan struct{})
	go func() {
		defer close(d1Done)
		d := ds[1]
		mockConnectRequest(t, d.srv)
		msg := mustReadIgnorePingPong(t, d.srv)
		req, ok := msg.(*message.UpstreamResumeRequest)
		if !assert.True(t, ok, "%T", msg) {
			return
		}
		mustWrite(t, d.srv, &message.UpstreamResumeResponse{
			RequestID:             req.RequestID,
			AssignedStreamIDAlias: 1,
			ResultCode:            message.ResultCodeSucceeded,
			ResultString:          "OK",
			ExtensionFields:       &message.UpstreamResumeResponseExtensionFields{},
		})

		var seqs []uint32
		for {
			msg := mustReadIgnorePingPong(t, d.srv)
			switch m := msg.(type) {
			case *message.UpstreamChunk:
				seqs = append(seqs, m.StreamChunk.SequenceNumber)
				mustWrite(t, d.srv, &message.UpstreamChunkAck{
					StreamIDAlias: 1,
					Results: []*message.UpstreamChunkResult{
						{
							SequenceNumber: m.StreamChunk.SequenceNumber,
							ResultCode:     message.ResultCodeSucceeded,
							ResultString:   "OK",
						},
					},
					DataIDAliases:   map[uint32]*message.DataID{},
					ExtensionFields: &message.UpstreamChunkAckExtensionFields{},
				})
				continue
			case *message.UpstreamCloseRequest:
				gotSeqs <- seqs
				mustWrite(t, d.srv, &message.UpstreamCloseResponse{
					RequestID:    m.RequestID,
					ResultCode:   message.ResultCodeSucceeded,
					ResultString: "OK",
				})
			}
			break
		}
	}()

	conn, err := Connect("dummy", TransportTest,
		WithConnPingInterval(time.Second),
		WithConnPingTimeout(time.Second),
	)
	require.NoError(t, err)

	var capture hookerAndEventHandler
	up, err := conn.OpenUpstream(ctx,
		"session_id",
		WithUpstreamQoS(message.QoSReliable),
		WithUpstreamFlushPolicyNone(),
		WithUpstreamResumedEventHandler(UpstreamResumedEventHandlerFunc(capture.UpstreamResumed)),
	)
	require.NoError(t, err)

	dataID := &message.DataID{
		Name: "name",
		Type: "type",
	}
	writeAndFlush := func(i int) {
		t.Helper()
		require.NoError(t, up.WriteDataPoints(ctx, dataID, &message.DataPoint{
			ElapsedTime: time.Duration(i),
			Payload:     []byte{1},
		}))
		require.NoError(t, up.Flush(ctx))
	}
	for i := range numUnacked {
		writeAndFlush(i)
	}
	select {
	case <-firstConnRead:
	case <-time.After(10 * time.Second):
		t.Fatal("server did not receive the chunks on the first connection")
	}

	ds[0].Close()
	require.Eventually(t, func() bool {
		capture.Lock()
		defer capture.Unlock()
		return len(capture.upstreamResumedEvents) > 0
	}, 10*time.Second, 10*time.Millisecond)

	// resume の後に flush した chunk は、再送の後に続く。
	writeAndFlush(numUnacked)

	require.NoError(t, up.Close(ctx))
	require.NoError(t, conn.Close(ctx))
	<-d0Done
	<-d1Done

	seqs := <-gotSeqs
	require.Len(t, seqs, numUnacked+1)
	for i, seq := range seqs {
		require.Equalf(t, uint32(i+1), seq, "chunk #%d on the new connection had sequence number %d", i+1, seq)
	}
}

// slowTransport は、armed の間、Write のたびに delay だけ待ってから書く。
// stallAfter が 0 より大きければ、armed にしてから stallAfter 回目の次の
// Write を release が閉じられるまで止める。
type slowTransport struct {
	transport.Transport
	delay      time.Duration
	stallAfter int32
	armed      atomic.Bool
	writes     atomic.Int32
	stalled    chan struct{}
	release    chan struct{}
}

func (w *slowTransport) Write(b []byte) error {
	if w.armed.Load() {
		n := w.writes.Add(1)
		if w.stallAfter > 0 && n == w.stallAfter+1 {
			close(w.stalled)
			<-w.release
		}
		time.Sleep(w.delay)
	}
	return w.Transport.Write(b)
}

func registerSlowTransport(t *testing.T, d *dialer, st *slowTransport) {
	t.Helper()
	RegisterDialer(TransportTest, func() transport.Dialer {
		return transport.DialerFunc(func(c transport.DialConfig) (transport.Transport, error) {
			if _, err := d.Dial(c); err != nil {
				return nil, err
			}
			return st, nil
		})
	})
}

// TestUpstream_Close_SendsCloseRequestAfterQueuedChunks は、Ack 待ちが
// closeTimeout で打ち切られても、flush 済みの chunk がすべて書かれてから
// UpstreamCloseRequest が送られることを検証する。
//
// オラクル: サーバーが CloseRequest より前に全 chunk を読むこと。書き込みは
// 1 つ 20ms かかり、全 chunk を書くには closeTimeout（100ms）より長くかかる。
// closeTimeout は書き込み 1 回より十分長くし、負荷で書き込みの間隔が延びても
// 止まったとみなさないようにする。
// Close が書き終わりを待たなければ、CloseRequest が残りの chunk を追い越して
// FAIL する。
func TestUpstream_Close_SendsCloseRequestAfterQueuedChunks(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	ctx := context.Background()

	const numChunks = 10

	d := newDialer(transport.NegotiationParams{})
	st := &slowTransport{
		Transport: d,
		delay:     20 * time.Millisecond,
	}
	registerSlowTransport(t, d, st)

	chunksBeforeClose := make(chan int, 1)
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		mockConnectRequest(t, d.srv)
		openReq := mustReadIgnorePingPong(t, d.srv).(*message.UpstreamOpenRequest)
		mustWrite(t, d.srv, &message.UpstreamOpenResponse{
			RequestID:             openReq.RequestID,
			AssignedStreamID:      uuid.MustParse("11111111-1111-1111-1111-111111111111"),
			AssignedStreamIDAlias: 1,
			ResultCode:            message.ResultCodeSucceeded,
			ResultString:          "OK",
			DataIDAliases:         map[uint32]*message.DataID{},
		})
		// Ack は返さない。Close の Ack 待ちは closeTimeout で打ち切られる。
		var n int
		for {
			msg := mustReadIgnorePingPong(t, d.srv)
			if closeReq, ok := msg.(*message.UpstreamCloseRequest); ok {
				chunksBeforeClose <- n
				mustWrite(t, d.srv, &message.UpstreamCloseResponse{
					RequestID:    closeReq.RequestID,
					ResultCode:   message.ResultCodeSucceeded,
					ResultString: "OK",
				})
				mustReadIgnorePingPong(t, d.srv)
				return
			}
			if _, ok := msg.(*message.UpstreamChunk); ok {
				n++
			}
		}
	}()

	conn, err := Connect("dummy", TransportTest)
	require.NoError(t, err)
	up, err := conn.OpenUpstream(ctx,
		"session_id",
		WithUpstreamQoS(message.QoSReliable),
		WithUpstreamFlushPolicyNone(),
		WithUpstreamCloseTimeout(100*time.Millisecond),
	)
	require.NoError(t, err)

	st.armed.Store(true)
	dataID := &message.DataID{
		Name: "name",
		Type: "type",
	}
	for i := range numChunks {
		require.NoError(t, up.WriteDataPoints(ctx, dataID, &message.DataPoint{
			ElapsedTime: time.Duration(i),
			Payload:     []byte{1},
		}))
		require.NoError(t, up.Flush(ctx))
	}

	require.NoError(t, up.Close(ctx))
	require.Equal(t, numChunks, <-chunksBeforeClose, "chunks read before the UpstreamCloseRequest")

	require.NoError(t, conn.Close(ctx))
	<-srvDone
}

// TestUpstream_Close_GivesUpWhenWritesStallAfterProgress は、chunk の書き込みが
// 進んだ後に止まった時、Close が最後に書けた時から closeTimeout 後に待つのを
// やめ、UpstreamCloseRequest を送って返ることを検証する。
//
// オラクル: Close が 2×closeTimeout と余裕以内に返り、エラーにならないこと。
// 書き込みの完了を締め切りなしに待つと、止まった Write が解放されるまで
// 返らず FAIL する。
func TestUpstream_Close_GivesUpWhenWritesStallAfterProgress(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	ctx := context.Background()

	const (
		numChunks    = 10
		closeTimeout = 300 * time.Millisecond
	)

	d := newDialer(transport.NegotiationParams{})
	st := &slowTransport{
		Transport:  d,
		delay:      20 * time.Millisecond,
		stallAfter: 5,
		stalled:    make(chan struct{}),
		release:    make(chan struct{}),
	}
	registerSlowTransport(t, d, st)
	defer func() {
		select {
		case <-st.release:
		default:
			close(st.release)
		}
	}()

	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		mockConnectRequest(t, d.srv)
		openReq := mustReadIgnorePingPong(t, d.srv).(*message.UpstreamOpenRequest)
		mustWrite(t, d.srv, &message.UpstreamOpenResponse{
			RequestID:             openReq.RequestID,
			AssignedStreamID:      uuid.MustParse("11111111-1111-1111-1111-111111111111"),
			AssignedStreamIDAlias: 1,
			ResultCode:            message.ResultCodeSucceeded,
			ResultString:          "OK",
			DataIDAliases:         map[uint32]*message.DataID{},
		})
		for {
			msg := mustReadIgnorePingPong(t, d.srv)
			if closeReq, ok := msg.(*message.UpstreamCloseRequest); ok {
				mustWrite(t, d.srv, &message.UpstreamCloseResponse{
					RequestID:    closeReq.RequestID,
					ResultCode:   message.ResultCodeSucceeded,
					ResultString: "OK",
				})
				// 止まっていた chunk の書き込みは、テストの終わりに release で
				// 解放されてから届く。Disconnect まで読み捨てる。
				for {
					if _, ok := mustReadIgnorePingPong(t, d.srv).(*message.Disconnect); ok {
						return
					}
				}
			}
		}
	}()

	conn, err := Connect("dummy", TransportTest)
	require.NoError(t, err)
	up, err := conn.OpenUpstream(ctx,
		"session_id",
		WithUpstreamQoS(message.QoSReliable),
		WithUpstreamFlushPolicyNone(),
		WithUpstreamCloseTimeout(closeTimeout),
	)
	require.NoError(t, err)

	st.armed.Store(true)
	dataID := &message.DataID{
		Name: "name",
		Type: "type",
	}
	for i := range numChunks {
		require.NoError(t, up.WriteDataPoints(ctx, dataID, &message.DataPoint{
			ElapsedTime: time.Duration(i),
			Payload:     []byte{1},
		}))
		require.NoError(t, up.Flush(ctx))
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- up.Close(ctx)
	}()
	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(2*closeTimeout + 2*time.Second):
		t.Fatal("Close did not return after the chunk writes stalled")
	}

	close(st.release)
	require.NoError(t, conn.Close(ctx))
	<-srvDone
}

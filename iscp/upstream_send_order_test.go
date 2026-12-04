package iscp_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	. "github.com/aptpod/iscp-go/iscp"
	"github.com/aptpod/iscp-go/message"
	"github.com/aptpod/iscp-go/transport"
)

// TestUpstream_SendsChunksInSequenceOrder は、flush が続けて起きても
// UpstreamChunk が払い出した sequence number の順で wire に乗ることを検証する。
//
// 逆順で届くと、サーバーは後の chunk を先に処理する。Unreliable の受信側が
// 欠けた sequence を待たずに飛ばす実装だと、遅れて届いた chunk は捨てられる
// （自動 flush の直後に明示的な Flush を呼ぶと、最後の 2 chunk で起きていた）。
//
// オラクル: 間を空けずに flush した chunk を、サーバーが読んだ順に並べると
// 1, 2, 3, ... になること。chunk ごとに goroutine を起動して送っていた
// 修正前は、goroutine の実行順で wire の順序が入れ替わり、FAIL する。
func TestUpstream_SendsChunksInSequenceOrder(t *testing.T) {
	defer goleak.VerifyNone(t)

	const numChunks = 1000

	d := newDialer(transport.NegotiationParams{})
	RegisterDialer(TransportTest, func() transport.Dialer { return d })

	gotSeqs := make(chan []uint32, 1)
	go func() {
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

		seqs := make([]uint32, 0, numChunks)
		for range numChunks {
			chunk := mustReadIgnorePingPong(t, d.srv).(*message.UpstreamChunk)
			seqs = append(seqs, chunk.StreamChunk.SequenceNumber)
			mustWrite(t, d.srv, &message.UpstreamChunkAck{
				StreamIDAlias: 1,
				Results: []*message.UpstreamChunkResult{
					{
						SequenceNumber: chunk.StreamChunk.SequenceNumber,
						ResultCode:     message.ResultCodeSucceeded,
						ResultString:   "OK",
					},
				},
				DataIDAliases:   map[uint32]*message.DataID{},
				ExtensionFields: &message.UpstreamChunkAckExtensionFields{},
			})
		}
		gotSeqs <- seqs

		closeReq := mustReadIgnorePingPong(t, d.srv).(*message.UpstreamCloseRequest)
		mustWrite(t, d.srv, &message.UpstreamCloseResponse{
			RequestID:    closeReq.RequestID,
			ResultCode:   message.ResultCodeSucceeded,
			ResultString: "OK",
		})
		mustReadIgnorePingPong(t, d.srv)
	}()

	ctx := context.Background()
	conn, err := Connect("dummy", TransportTest)
	require.NoError(t, err)

	up, err := conn.OpenUpstream(ctx,
		"session_id",
		WithUpstreamQoS(message.QoSUnreliable),
		WithUpstreamFlushPolicyNone(),
	)
	require.NoError(t, err)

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

	var seqs []uint32
	select {
	case seqs = <-gotSeqs:
	case <-time.After(10 * time.Second):
		t.Fatal("server did not receive all chunks")
	}
	require.Len(t, seqs, numChunks)
	for i, seq := range seqs {
		require.Equalf(t, uint32(i+1), seq, "chunk #%d on the wire had sequence number %d", i+1, seq)
	}

	require.NoError(t, up.Close(ctx))
	require.NoError(t, conn.Close(ctx))
}

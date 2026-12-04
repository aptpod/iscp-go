package iscp

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/aptpod/iscp-go/message"
	"github.com/aptpod/iscp-go/wire"
)

// pendingChunk は、flush で払い出した後まだ wire に書いていない UpstreamChunk。
type pendingChunk struct {
	ctx      context.Context
	msg      *message.UpstreamChunk
	resultCh chan *message.UpstreamChunkResult
}

// chunkSendQueue は、flush が払い出した UpstreamChunk を払い出した順に
// 送信用の goroutine（sendLoop）へ渡す FIFO。sendLoop 1 本が直列に書くので、
// chunk は sequence number の順で wire に乗る。
//
// push は待たない（長さの上限を持たない）。flush（= flushLoop）を wire の
// 書き込みで止めないためで、送信が詰まった分はメモリに積まれる。
type chunkSendQueue struct {
	mu    sync.Mutex
	cond  *sync.Cond
	items []pendingChunk
	// sending は、pop で取り出した chunk を sendLoop が書いている間 true。
	sending bool
	// lastSent は、最後に chunk を書き終えた時刻。
	lastSent time.Time
	// pendingSince は、空のキューに chunk が積まれた時刻。
	pendingSince time.Time
	closed       bool
}

// errChunkWriteStalled は、キューに chunk が残ったまま書き込みが進まないことを表す。
var errChunkWriteStalled = errors.New("queued upstream chunks are not being written")

func newChunkSendQueue() *chunkSendQueue {
	q := &chunkSendQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// push は c を末尾に積む。close の後は積まずに false を返す。
func (q *chunkSendQueue) push(c pendingChunk) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	if len(q.items) == 0 && !q.sending {
		q.pendingSince = time.Now()
	}
	q.items = append(q.items, c)
	q.cond.Broadcast()
	return true
}

// pop は先頭を取り出す。空なら積まれるまで待つ。close の後に空になったら
// false を返す（close の前に積まれた分は取り出し切る）。取り出した chunk を
// 書き終えたら sent を呼ぶ。
func (q *chunkSendQueue) pop() (pendingChunk, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 && !q.closed {
		q.cond.Wait()
	}
	if len(q.items) == 0 {
		return pendingChunk{}, false
	}
	c := q.items[0]
	q.items[0] = pendingChunk{}
	q.items = q.items[1:]
	q.sending = true
	return c, true
}

// sent は、pop で取り出した chunk の書き込みが終わったこと（成否は問わない）を記録する。
func (q *chunkSendQueue) sent() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sending = false
	q.lastSent = time.Now()
	q.cond.Broadcast()
}

// waitSent は、積まれた chunk を sendLoop が書き終えるまで待つ。
//
// 書き込みが進んでいる間は待ち続ける。deadline を過ぎ、かつ最後に chunk を
// 書き終えてから（キューが空だった後なら積まれてから）stall の間書き込みが
// 進まなければ、errChunkWriteStalled を返す。ctx が終わったら ctx.Err() を返す。
func (q *chunkSendQueue) waitSent(ctx context.Context, deadline time.Time, stall time.Duration) error {
	// Broadcast は q.mu を取ってから呼ぶ。待ち手が条件を確かめてから
	// Wait に入るまでの間に起こして取りこぼすのを防ぐ。
	wake := func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		q.cond.Broadcast()
	}
	stop := context.AfterFunc(ctx, wake)
	defer stop()
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) > 0 || q.sending {
		if err := ctx.Err(); err != nil {
			return err
		}
		progress := q.lastSent
		if q.pendingSince.After(progress) {
			progress = q.pendingSince
		}
		limit := deadline
		if l := progress.Add(stall); l.After(limit) {
			limit = l
		}
		d := time.Until(limit)
		if d <= 0 {
			return errChunkWriteStalled
		}
		if timer == nil {
			timer = time.AfterFunc(d, wake)
		} else {
			timer.Reset(d)
		}
		q.cond.Wait()
	}
	return nil
}

// close は以降の push を断り、残りを取り出し切った sendLoop を終わらせる。
func (q *chunkSendQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.cond.Broadcast()
}

// sendLoop は q の chunk を積まれた順に wireConn へ書き、Ack 待ちは chunk ごとの
// goroutine に任せる。q が close され、残りを書き終えたら終わる。
//
// 書き先は run() を始めた時の接続に固定する。切断の後に残った chunk を
// resume 後の新しい接続へ書くと、Reliable では resume の再送と重なる。
// 古い接続に残った chunk は、Reliable なら resume で再送され、Unreliable
// なら欠ける。
//
// run() の errgroup には入れない。再接続で run() が終わる時に、古い接続への
// 書き込みの完了を待たせないため。
func (u *Upstream) sendLoop(q *chunkSendQueue, wireConn *wire.ClientConn) {
	for {
		c, ok := q.pop()
		if !ok {
			return
		}
		err := u.sendChunkOn(wireConn, c.msg)
		q.sent()
		if err != nil {
			continue
		}
		go u.waitAck(c.ctx, c.msg, c.resultCh)
	}
}

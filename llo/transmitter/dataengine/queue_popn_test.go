package dataengine

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"
)

func Test_Queue_BlockingPopN(t *testing.T) {
	t.Parallel()

	newQueue := func(t *testing.T, ts []*Transmission) TransmitQueue {
		tq := NewTransmitQueue(logger.Test(t), sURL, 100, &mockAsyncDeleter{})
		require.NoError(t, tq.Init(ts))
		return tq
	}
	seqNrs := func(ts []*Transmission) (out []uint64) {
		for _, t := range ts {
			out = append(out, t.SeqNr)
		}
		return out
	}

	t.Run("returns what is queued up to max, newest first", func(t *testing.T) {
		tq := newQueue(t, makeSampleTransmissions(5, sURL))
		assert.Equal(t, []uint64{4, 3, 2}, seqNrs(tq.BlockingPopN(3, 0)))
		assert.Equal(t, []uint64{1, 0}, seqNrs(tq.BlockingPopN(3, 0)))
		assert.True(t, tq.IsEmpty())
	})

	t.Run("a max of one behaves as BlockingPop", func(t *testing.T) {
		tq := newQueue(t, makeSampleTransmissions(2, sURL))
		assert.Equal(t, []uint64{1}, seqNrs(tq.BlockingPopN(1, time.Hour)))
	})

	t.Run("waits for the first item", func(t *testing.T) {
		tq := newQueue(t, nil)
		ts := makeSampleTransmissions(1, sURL)
		got := make(chan []*Transmission, 1)
		go func() { got <- tq.BlockingPopN(10, 0) }()
		time.Sleep(10 * time.Millisecond)
		require.True(t, tq.Push(ts[0]))
		select {
		case r := <-got:
			assert.Equal(t, ts, r)
		case <-time.After(tests.WaitTimeout(t)):
			t.Fatal("expected BlockingPopN to return")
		}
	})

	t.Run("lingers for items pushed after the first", func(t *testing.T) {
		ts := makeSampleTransmissions(3, sURL)
		tq := newQueue(t, ts[:1])
		got := make(chan []*Transmission, 1)
		go func() { got <- tq.BlockingPopN(3, tests.WaitTimeout(t)) }()
		time.Sleep(10 * time.Millisecond)
		require.True(t, tq.Push(ts[1]))
		require.True(t, tq.Push(ts[2]))
		select {
		case r := <-got:
			// Full before the linger ended, so it returned early.
			assert.Len(t, r, 3)
		case <-time.After(tests.WaitTimeout(t)):
			t.Fatal("expected BlockingPopN to return once full")
		}
	})

	t.Run("returns after linger on a quiet queue", func(t *testing.T) {
		tq := newQueue(t, makeSampleTransmissions(1, sURL))
		start := time.Now()
		r := tq.BlockingPopN(10, 30*time.Millisecond)
		assert.Len(t, r, 1)
		assert.GreaterOrEqual(t, time.Since(start), 30*time.Millisecond)
	})

	t.Run("returns nil once closed", func(t *testing.T) {
		tq := newQueue(t, nil)
		require.NoError(t, tq.Start(t.Context()))
		got := make(chan []*Transmission, 1)
		go func() { got <- tq.BlockingPopN(10, time.Hour) }()
		time.Sleep(10 * time.Millisecond)
		require.NoError(t, tq.Close())
		select {
		case r := <-got:
			assert.Nil(t, r)
		case <-time.After(tests.WaitTimeout(t)):
			t.Fatal("expected BlockingPopN to return on close")
		}
	})
}

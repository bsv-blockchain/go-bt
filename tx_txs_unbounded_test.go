package bt_test

import (
	"bytes"
	"encoding/binary"
	"math"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-bt/v2"
)

// TestTxsReadFromUnboundedCount verifies that Txs.ReadFrom does not size its
// backing slice from the untrusted leading varint tx-count.
//
// A 9-byte "ff ff..ff" varint declares 2^64-1 txs, which used to panic with
// "makeslice: len out of range" before a single tx was read. Smaller counts do
// not panic but still buy an allocation far larger than the stream, so each case
// also measures what the call allocates.
func TestTxsReadFromUnboundedCount(t *testing.T) {
	for _, tc := range []struct {
		name     string
		declared uint64
	}{
		{name: "2^64-1 txs", declared: math.MaxUint64},
		{name: "2^32 txs", declared: 1 << 32},
		{name: "2^20 txs", declared: 1 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The count, then no tx data at all.
			r := bytes.NewReader(bt.VarInt(tc.declared).Bytes())
			txs := &bt.Txs{}

			var (
				err           error
				before, after runtime.MemStats
			)

			runtime.GC()
			runtime.ReadMemStats(&before)

			require.NotPanics(t, func() {
				_, err = txs.ReadFrom(r)
			})

			runtime.ReadMemStats(&after)

			require.Error(t, err, "a stream declaring %d txs and sending none must fail", tc.declared)
			require.Empty(t, *txs)

			// Generous next to the 64 KiB the count may buy, because -race inflates the
			// per-allocation overhead.
			allocated := after.TotalAlloc - before.TotalAlloc
			require.Less(t, allocated, uint64(1<<20),
				"allocation must not follow the %d txs declared (got %d bytes)", tc.declared, allocated)
		})
	}
}

// TestTxsReadFromGrowsPastInitialCap verifies that a block with more txs than
// Txs.ReadFrom pre-allocates room for still decodes in full, and that a stream
// cut short leaves only the txs that arrived.
func TestTxsReadFromGrowsPastInitialCap(t *testing.T) {
	const (
		txCount = 20_000 // well past the initial capacity of 8,192
		txSize  = 10     // version(4) + no inputs(1) + no outputs(1) + locktime(4)
	)

	header := bt.VarInt(txCount).Bytes()
	stream := append(make([]byte, 0, len(header)+txCount*txSize), header...)

	for i := uint32(0); i < txCount; i++ {
		// A distinct version per tx, so a lost or reordered one shows up.
		stream = binary.LittleEndian.AppendUint32(stream, i)
		stream = append(stream, 0, 0, 0, 0, 0, 0)
	}

	requireTxs := func(t *testing.T, txs bt.Txs, want int) {
		t.Helper()

		require.Len(t, txs, want)

		for i, tx := range txs {
			require.NotNil(t, tx, "tx %d", i)
			require.Equal(t, uint32(i), tx.Version, "tx %d", i)
		}
	}

	t.Run("complete stream", func(t *testing.T) {
		var txs bt.Txs

		n, err := txs.ReadFrom(bytes.NewReader(stream))
		require.NoError(t, err)
		require.Equal(t, int64(len(stream)), n)
		requireTxs(t, txs, txCount)
	})

	t.Run("cut short inside a tx", func(t *testing.T) {
		const decoded = 12_000 // also past the initial capacity

		short := stream[:len(header)+decoded*txSize+txSize/2]

		var txs bt.Txs

		n, err := txs.ReadFrom(bytes.NewReader(short))
		require.Error(t, err)
		require.Equal(t, int64(len(short)), n)
		requireTxs(t, txs, decoded)
	})
}

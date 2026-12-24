package idxfile

import (
	"io"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v5/plumbing"
)

func twoEntryIndex(t *testing.T) (*MemoryIndex, plumbing.Hash, plumbing.Hash) {
	t.Helper()

	small := plumbing.NewHash("1111111111111111111111111111111111111111")
	large := plumbing.NewHash("2222222222222222222222222222222222222222")

	writer := new(Writer)
	require.NoError(t, writer.OnHeader(2))
	require.NoError(t, writer.OnInflatedObjectContent(small, 12, 0, nil))
	require.NoError(t, writer.OnInflatedObjectContent(large, math.MaxUint32, 0, nil))
	require.NoError(t, writer.OnFooter(plumbing.NewHash("3333333333333333333333333333333333333333")))
	index, err := writer.Index()
	require.NoError(t, err)

	return index, small, large
}

func TestFindOffsetRecordsNoReverseEntry(t *testing.T) {
	index, _, _ := twoEntryIndex(t)

	entries, err := index.Entries()
	require.NoError(t, err)
	for {
		entry, err := entries.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		offset, err := index.FindOffset(entry.Hash)
		require.NoError(t, err)
		require.Equal(t, int64(entry.Offset), offset)
	}

	require.Empty(t, index.offsetHash)
}

func TestFindHashOnMalformedIndex(t *testing.T) {
	index, small, large := twoEntryIndex(t)
	index.Offset64 = nil

	offset, err := index.FindOffset(small)
	require.NoError(t, err)
	require.Equal(t, int64(12), offset)
	_, err = index.FindOffset(large)
	require.ErrorIs(t, err, ErrMalformedIdxFile)

	_, err = index.FindHash(offset)
	require.ErrorIs(t, err, ErrMalformedIdxFile)
	_, err = index.FindHash(offset)
	require.ErrorIs(t, err, plumbing.ErrObjectNotFound)
}

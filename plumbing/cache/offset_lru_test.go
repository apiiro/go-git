package cache

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v5/plumbing"
)

var (
	firstPack = plumbing.NewHash("1111111111111111111111111111111111111111")
	otherPack = plumbing.NewHash("2222222222222222222222222222222222222222")
)

func requireKept(t *testing.T, c ObjectByOffset, pack plumbing.Hash, offset int64, want plumbing.EncodedObject) {
	t.Helper()

	got, ok := c.GetByOffset(pack, offset)
	require.Equal(t, want != nil, ok)
	if want != nil {
		require.Same(t, want, got)
	}
}

func sizedObject(size FileSize) *hashCountingObject {
	return &hashCountingObject{dummyObject: dummyObject{size: size}}
}

func TestOffsetEntriesAreBoundedAndEvictLeastRecentlyUsed(t *testing.T) {
	c := NewObjectLRU(2 * Byte)
	first, second, third, big := sizedObject(Byte), sizedObject(Byte), sizedObject(Byte), sizedObject(3*Byte)

	c.PutByOffset(firstPack, 1, first)
	c.PutByOffset(firstPack, 2, second)
	requireKept(t, c, firstPack, 1, first)
	c.PutByOffset(firstPack, 3, third)
	c.PutByOffset(firstPack, 4, big)

	requireKept(t, c, firstPack, 1, first)
	requireKept(t, c, firstPack, 2, nil)
	requireKept(t, c, firstPack, 3, third)
	requireKept(t, c, firstPack, 4, nil)
	require.Zero(t, first.hashCalls+second.hashCalls+third.hashCalls+big.hashCalls)
}

func TestOffsetEntriesAreSeparatePerPackAndFromHashEntries(t *testing.T) {
	c := NewObjectLRU(4 * Byte)
	first, other := sizedObject(Byte), sizedObject(Byte)
	hashed := newObject("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 2*Byte)

	c.Put(hashed)
	c.PutByOffset(firstPack, 1, first)
	c.PutByOffset(otherPack, 1, other)

	requireKept(t, c, firstPack, 1, first)
	requireKept(t, c, otherPack, 1, other)
	_, ok := c.Get(hashed.Hash())
	require.True(t, ok)
}

func TestHashAndOffsetEntriesShareTheSizeBudget(t *testing.T) {
	c := NewObjectLRU(2 * Byte)
	hashed := newObject("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Byte)

	retrievable := func() (hashKept bool, offsets []int64) {
		var total FileSize
		if obj, ok := c.Get(hashed.Hash()); ok {
			hashKept, total = true, total+FileSize(obj.Size())
		}
		for _, offset := range []int64{1, 2, 3} {
			if obj, ok := c.GetByOffset(firstPack, offset); ok {
				offsets, total = append(offsets, offset), total+FileSize(obj.Size())
			}
		}
		require.LessOrEqual(t, total, c.MaxSize)

		return hashKept, offsets
	}

	c.PutByOffset(firstPack, 1, sizedObject(Byte))
	c.PutByOffset(firstPack, 2, sizedObject(Byte))
	c.Put(hashed)

	hashKept, offsets := retrievable()
	require.True(t, hashKept)
	require.Equal(t, []int64{2}, offsets)

	c.PutByOffset(firstPack, 3, sizedObject(Byte))

	hashKept, offsets = retrievable()
	require.False(t, hashKept)
	require.Equal(t, []int64{2, 3}, offsets)
}

func TestClearEmptiesOffsetEntries(t *testing.T) {
	for name, c := range map[string]Object{
		"object LRU":  NewObjectLRUDefault(),
		"third party": struct{ Object }{NewObjectLRUDefault()},
	} {
		t.Run(name, func(t *testing.T) {
			offsets := WithOffsets(c)
			hashed := newObject("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Byte)
			offsets.Put(hashed)
			offsets.PutByOffset(firstPack, 1, sizedObject(Byte))

			offsets.Clear()

			requireKept(t, offsets, firstPack, 1, nil)
			_, ok := offsets.Get(hashed.Hash())
			require.False(t, ok)
		})
	}
}

func TestWithOffsets(t *testing.T) {
	require.True(t, WithOffsets(nil) == nil)

	lru := NewObjectLRU(Byte)
	require.Same(t, lru, WithOffsets(lru))

	wrapped := WithOffsets(struct{ Object }{lru})
	require.Same(t, wrapped, WithOffsets(wrapped))

	fits, tooBig := sizedObject(DefaultMaxSize), sizedObject(DefaultMaxSize+Byte)
	wrapped.PutByOffset(firstPack, 1, fits)
	wrapped.PutByOffset(firstPack, 2, tooBig)
	requireKept(t, wrapped, firstPack, 1, fits)
	requireKept(t, wrapped, firstPack, 2, nil)
}

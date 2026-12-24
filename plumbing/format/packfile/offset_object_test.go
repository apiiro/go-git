package packfile

import (
	"bytes"
	"cmp"
	"io"
	"testing"

	"github.com/go-git/go-billy/v5/memfs"
	"github.com/go-git/go-billy/v5/util"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/idxfile"
)

type ChainLink struct {
	Type     plumbing.ObjectType
	Content  []byte
	Delta    []byte
	Distance int64
}

func BuildChainPack(t *testing.T, links ...ChainLink) []byte {
	t.Helper()

	objects := make([]testPackObject, 0, len(links))
	for i, link := range links {
		object := testPackObject{typ: link.Type, content: link.Content}
		if link.Type.IsDelta() {
			previous := links[cmp.Or(i, len(links))-1].Content
			object.content = link.Delta
			if object.content == nil {
				object.content = DiffDelta(previous, link.Content)
			}
			object.reference = plumbing.ComputeHash(plumbing.BlobObject, previous)
			object.offsetDeltaDistance = cmp.Or(link.Distance, -1)
		}
		objects = append(objects, object)
	}

	pack, _ := buildTestPack(t, objects...)
	return pack
}

func EntryOffsets(t *testing.T, pack []byte) []int64 {
	t.Helper()

	scanner := NewScanner(bytes.NewReader(pack))
	_, count, err := scanner.Header()
	require.NoError(t, err)

	offsets := make([]int64, 0, count)
	for range count {
		header, err := scanner.NextObjectHeader()
		require.NoError(t, err)
		offsets = append(offsets, header.Offset)
	}

	return offsets
}

type PutRecorder struct {
	cache.Object
	Puts []plumbing.EncodedObject
}

func (r *PutRecorder) Put(o plumbing.EncodedObject) {
	r.Puts = append(r.Puts, o)
	r.Object.Put(o)
}

func TestOffsetOnlyBaseIsNeverHashed(t *testing.T) {
	root := bytes.Repeat([]byte("offset only base content\n"), 20)
	middle := append(append([]byte{}, root...), "middle\n"...)
	pack := BuildChainPack(t,
		ChainLink{Type: plumbing.BlobObject, Content: root},
		ChainLink{Type: plumbing.OFSDeltaObject, Content: middle},
	)

	offset := EntryOffsets(t, pack)[1]

	fs := memfs.New()
	require.NoError(t, util.WriteFile(fs, "pack", pack, 0o600))
	file, err := fs.Open("pack")
	require.NoError(t, err)

	recorder := &PutRecorder{Object: cache.NewObjectLRUDefault()}
	p := NewPackfileWithCache(idxfile.NewMemoryIndex(), fs, file, recorder, 0)

	decoded, err := p.baseAtOffset(offset)
	require.NoError(t, err)
	require.IsType(t, &offsetObject{}, decoded)
	require.Empty(t, recorder.Puts)

	cached, err := p.baseAtOffset(offset)
	require.NoError(t, err)
	require.Same(t, decoded, cached)

	known := plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	named, ok := p.cachedByOffset(offset, known)
	require.True(t, ok)
	require.Equal(t, known, named.Hash())

	_, err = cached.(*offsetObject).Write([]byte("probe"))
	require.NoError(t, err)
	require.Equal(t,
		plumbing.ComputeHash(plumbing.BlobObject, append(append([]byte{}, middle...), "probe"...)),
		cached.Hash())
}

func TestLargeOffsetBaseIsNotMaterialized(t *testing.T) {
	large := bytes.Repeat([]byte("large offset base content\n"), 1000)
	small := large[:smallObjectThreshold]

	for _, tc := range []struct {
		name      string
		base      []byte
		threshold int64
		lazy      bool
	}{
		{name: "no threshold", base: large, threshold: 0},
		{name: "threshold at the base length", base: large, threshold: int64(len(large))},
		{name: "threshold below the base length", base: large, threshold: int64(len(large)) - 1, lazy: true},
		{name: "small base above the threshold", base: small, threshold: int64(len(small)) - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := tc.base[:100]
			pack := BuildChainPack(t,
				ChainLink{Type: plumbing.BlobObject, Content: tc.base},
				ChainLink{Type: plumbing.OFSDeltaObject, Content: result},
			)
			offsets := EntryOffsets(t, pack)
			deltaHash := plumbing.ComputeHash(plumbing.BlobObject, result)

			var checksum plumbing.Hash
			copy(checksum[:], pack[len(pack)-len(checksum):])

			writer := new(idxfile.Writer)
			writer.Add(plumbing.ComputeHash(plumbing.BlobObject, tc.base), uint64(offsets[0]), 0)
			writer.Add(deltaHash, uint64(offsets[1]), 0)
			require.NoError(t, writer.OnFooter(checksum))
			index, err := writer.Index()
			require.NoError(t, err)

			fs := memfs.New()
			require.NoError(t, util.WriteFile(fs, "pack", pack, 0o600))
			file, err := fs.Open("pack")
			require.NoError(t, err)

			zeroHashed := &plumbing.MemoryObject{}
			zeroHashed.SetType(plumbing.BlobObject)
			zeroHashed.SetSize(5)
			require.True(t, zeroHashed.Hash().IsZero())
			objects := cache.NewObjectLRUDefault()
			objects.Put(zeroHashed)

			recorder := &PutRecorder{Object: objects}
			p := NewPackfileWithCache(index, fs, file, recorder, tc.threshold)

			obj, err := p.Get(deltaHash)
			require.NoError(t, err)
			reader, err := obj.Reader()
			require.NoError(t, err)
			content, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.Equal(t, result, content)

			_, kept := p.deltaBaseCache.GetByOffset(checksum, offsets[0])
			require.Equal(t, !tc.lazy, kept)
			require.Len(t, recorder.Puts, 1)
			require.Equal(t, deltaHash, recorder.Puts[0].Hash())

			decoded, err := p.baseAtOffset(offsets[0])
			require.NoError(t, err)
			if tc.lazy {
				require.IsType(t, &FSObject{}, decoded)
			} else {
				require.IsType(t, &offsetObject{}, decoded)
			}
		})
	}
}

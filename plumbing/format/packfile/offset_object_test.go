package packfile

import (
	"bytes"
	"cmp"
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

	_, err = cached.(*offsetObject).Write([]byte("probe"))
	require.NoError(t, err)
	require.Equal(t,
		plumbing.ComputeHash(plumbing.BlobObject, append(append([]byte{}, middle...), "probe"...)),
		cached.Hash())
}

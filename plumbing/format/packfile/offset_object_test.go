package packfile

import (
	"bytes"
	"testing"

	"github.com/go-git/go-billy/v5/memfs"
	"github.com/go-git/go-billy/v5/util"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/idxfile"
)

type ChainLink struct {
	Type    plumbing.ObjectType
	Content []byte
	Delta   []byte
}

func BuildChainPack(t *testing.T, links ...ChainLink) []byte {
	t.Helper()

	objects := make([]testPackObject, 0, len(links))
	for i, link := range links {
		object := testPackObject{typ: link.Type, content: link.Content}
		if link.Type.IsDelta() {
			previous := links[i-1].Content
			object.content = link.Delta
			if object.content == nil {
				object.content = DiffDelta(previous, link.Content)
			}
			object.reference = plumbing.ComputeHash(plumbing.BlobObject, previous)
			object.offsetDeltaDistance = -1
		}
		objects = append(objects, object)
	}

	return buildTestPack(t, objects...)
}

type putRecorder struct {
	cache.Object
	puts []plumbing.EncodedObject
}

func (r *putRecorder) Put(o plumbing.EncodedObject) {
	r.puts = append(r.puts, o)
	r.Object.Put(o)
}

func TestOffsetOnlyBaseIsNeverHashed(t *testing.T) {
	root := bytes.Repeat([]byte("offset only base content\n"), 20)
	middle := append(append([]byte{}, root...), "middle\n"...)
	pack := BuildChainPack(t,
		ChainLink{Type: plumbing.BlobObject, Content: root},
		ChainLink{Type: plumbing.OFSDeltaObject, Content: middle},
	)

	scanner := NewScanner(bytes.NewReader(pack))
	_, _, err := scanner.Header()
	require.NoError(t, err)
	_, err = scanner.NextObjectHeader()
	require.NoError(t, err)
	_, _, err = scanner.NextObject(&bytes.Buffer{})
	require.NoError(t, err)
	header, err := scanner.NextObjectHeader()
	require.NoError(t, err)

	fs := memfs.New()
	require.NoError(t, util.WriteFile(fs, "pack", pack, 0o600))
	file, err := fs.Open("pack")
	require.NoError(t, err)

	recorder := &putRecorder{Object: cache.NewObjectLRUDefault()}
	p := NewPackfileWithCache(idxfile.NewMemoryIndex(), fs, file, recorder, 0)

	decoded, err := p.baseAtOffset(header.Offset)
	require.NoError(t, err)
	require.IsType(t, &offsetObject{}, decoded)
	require.Empty(t, recorder.puts)

	cached, err := p.baseAtOffset(header.Offset)
	require.NoError(t, err)
	require.Same(t, decoded, cached)

	_, err = cached.(*offsetObject).Write([]byte("probe"))
	require.NoError(t, err)
	require.Equal(t,
		plumbing.ComputeHash(plumbing.BlobObject, append(append([]byte{}, middle...), "probe"...)),
		cached.Hash())
}

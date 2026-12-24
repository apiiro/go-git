package packfile

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/binary"
	"io"
	"testing"

	"github.com/go-git/go-billy/v5/memfs"
	"github.com/go-git/go-billy/v5/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/idxfile"
	gogitbinary "github.com/go-git/go-git/v5/utils/binary"
)

func TestParserRejectsDeepDeltaChain(t *testing.T) {
	t.Parallel()

	pack := buildLinearDeltaChainPack(t, maxDeltaChainDepth+1)
	scanner := NewScanner(bytes.NewReader(pack))
	parser, err := NewParser(scanner)
	require.NoError(t, err)

	_, err = parser.Parse()
	require.ErrorIs(t, err, ErrMalformedPackFile)
	require.ErrorContains(t, err, "delta chain depth")
}

func TestParserAcceptsMaxDepthDeltaChain(t *testing.T) {
	t.Parallel()

	pack := buildLinearDeltaChainPack(t, maxDeltaChainDepth)
	scanner := NewScanner(bytes.NewReader(pack))
	parser, err := NewParser(scanner)
	require.NoError(t, err)

	_, err = parser.Parse()
	require.NoError(t, err)
}

// buildLinearDeltaChainPack returns a pack containing one base blob followed
// by deltaCount OFS deltas, each referencing the immediately preceding object.
// The resulting chain depth (counting only delta links) equals deltaCount.
func buildLinearDeltaChainPack(t *testing.T, deltaCount int) []byte {
	t.Helper()

	objects := make([]testPackObject, 0, deltaCount+1)
	objects = append(objects, testPackObject{
		typ:     plumbing.BlobObject,
		content: []byte{0, 0},
	})
	for i := range deltaCount {
		content := []byte{byte(i + 1), byte((i + 1) >> 8)}
		delta := buildDelta(2, 2, insertOp(content))
		objects = append(objects, testPackObject{
			typ:                 plumbing.OFSDeltaObject,
			content:             delta,
			offsetDeltaDistance: -1,
		})
	}
	pack, _ := buildTestPack(t, objects...)
	return pack
}

type testPackObject struct {
	typ                 plumbing.ObjectType
	declaredSize        int64
	content             []byte
	reference           plumbing.Hash
	offsetDeltaDistance int64 // for OFS deltas; -1 means "previous object"
}

// buildTestPack assembles a pack with the given objects, returning the raw
// pack bytes.
func buildTestPack(t *testing.T, objects ...testPackObject) ([]byte, []int64) {
	t.Helper()

	var body bytes.Buffer
	body.WriteString("PACK")
	require.NoError(t, binary.Write(&body, binary.BigEndian, uint32(2)))
	require.NoError(t, binary.Write(&body, binary.BigEndian, uint32(len(objects))))

	offsets := make([]int64, 0, len(objects))
	for _, obj := range objects {
		offsets = append(offsets, int64(body.Len()))
		declaredSize := obj.declaredSize
		if declaredSize == 0 && len(obj.content) > 0 {
			declaredSize = int64(len(obj.content))
		}

		writeTestObjectHeader(&body, obj.typ, declaredSize)
		switch obj.typ {
		case plumbing.REFDeltaObject:
			body.Write(obj.reference[:])
		case plumbing.OFSDeltaObject:
			distance := obj.offsetDeltaDistance
			if distance == -1 {
				// Reference the immediately preceding object.
				distance = offsets[len(offsets)-1] - offsets[len(offsets)-2]
			}
			require.NoError(t, gogitbinary.WriteVariableWidthInt(&body, distance))
		}
		body.Write(zlibCompress(t, obj.content))
	}

	sum := sha1.Sum(body.Bytes())
	body.Write(sum[:])
	return body.Bytes(), offsets
}

func writeTestObjectHeader(w io.ByteWriter, typ plumbing.ObjectType, size int64) {
	remaining := uint64(size)
	first := byte(typ)<<4 | byte(remaining&0x0f)
	remaining >>= 4
	if remaining > 0 {
		first |= 0x80
	}
	_ = w.WriteByte(first)

	for remaining > 0 {
		next := byte(remaining & 0x7f)
		remaining >>= 7
		if remaining > 0 {
			next |= 0x80
		}
		_ = w.WriteByte(next)
	}
}

func zlibCompress(t *testing.T, content []byte) []byte {
	t.Helper()

	var compressed bytes.Buffer
	zw := zlib.NewWriter(&compressed)
	_, err := zw.Write(content)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return compressed.Bytes()
}

func TestPackfileDoesNotCacheFailedDecode(t *testing.T) {
	t.Parallel()

	shortDelta := buildDelta(len(decodeBaseContent), len(decodeTargetContent), insertOp(decodeTargetContent[:3]))

	for _, tc := range append(decodeCases(8, shortDelta), unreadableBaseCases()...) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			objectCache := cache.NewObjectLRUDefault()
			p := openTestPackfile(t, objectCache, tc)
			hash := tc.hashes[len(tc.hashes)-1]

			for range 2 {
				_, err := p.Get(hash)
				require.ErrorIs(t, err, tc.decodeErr)

				_, cached := objectCache.Get(hash)
				assert.False(t, cached)
			}
		})
	}
}

func TestPackfileCachesDecodedObject(t *testing.T) {
	t.Parallel()

	delta := buildDelta(len(decodeBaseContent), len(decodeTargetContent), insertOp(decodeTargetContent))

	for _, tc := range decodeCases(0, delta) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			objectCache := cache.NewObjectLRUDefault()
			p := openTestPackfile(t, objectCache, tc)
			hash := tc.hashes[len(tc.hashes)-1]

			obj, err := p.Get(hash)
			require.NoError(t, err)

			r, err := obj.Reader()
			require.NoError(t, err)
			content, err := io.ReadAll(r)
			require.NoError(t, err)
			assert.Equal(t, hash, plumbing.ComputeHash(obj.Type(), content))

			cached, ok := objectCache.Get(hash)
			require.True(t, ok)
			assert.Same(t, obj, cached)
		})
	}
}

var (
	decodeBaseContent   = []byte("base content")
	decodeTargetContent = []byte("target")
)

type decodeCase struct {
	name      string
	objects   []testPackObject
	hashes    []plumbing.Hash
	cut       int
	decodeErr error
}

func decodeCases(cut int, delta []byte) []decodeCase {
	base := testPackObject{typ: plumbing.BlobObject, content: decodeBaseContent}
	baseHash := plumbing.ComputeHash(plumbing.BlobObject, decodeBaseContent)
	hashes := []plumbing.Hash{baseHash, plumbing.ComputeHash(plumbing.BlobObject, decodeTargetContent)}

	return []decodeCase{
		{
			name:      "regular object",
			objects:   []testPackObject{base},
			hashes:    hashes[:1],
			cut:       cut,
			decodeErr: io.ErrUnexpectedEOF,
		},
		{
			name:      "offset delta",
			objects:   []testPackObject{base, {typ: plumbing.OFSDeltaObject, content: delta, offsetDeltaDistance: -1}},
			hashes:    hashes,
			decodeErr: ErrInvalidDelta,
		},
		{
			name:      "reference delta",
			objects:   []testPackObject{base, {typ: plumbing.REFDeltaObject, content: delta, reference: baseHash}},
			hashes:    hashes,
			decodeErr: ErrInvalidDelta,
		},
	}
}

func unreadableBaseCases() []decodeCase {
	content := make([]byte, smallObjectThreshold+2)
	base := testPackObject{typ: plumbing.BlobObject, content: content, declaredSize: smallObjectThreshold + 1}
	baseHash := plumbing.ComputeHash(plumbing.BlobObject, content)
	delta := buildDelta(smallObjectThreshold+1, len(decodeTargetContent), insertOp(decodeTargetContent))
	hashes := []plumbing.Hash{baseHash, plumbing.ComputeHash(plumbing.BlobObject, decodeTargetContent)}

	return []decodeCase{
		{
			name:      "offset delta with unreadable base",
			objects:   []testPackObject{base, {typ: plumbing.OFSDeltaObject, content: delta, offsetDeltaDistance: -1}},
			hashes:    hashes,
			decodeErr: ErrInflatedSizeMismatch,
		},
		{
			name:      "reference delta with unreadable base",
			objects:   []testPackObject{base, {typ: plumbing.REFDeltaObject, content: delta, reference: baseHash}},
			hashes:    hashes,
			decodeErr: ErrInflatedSizeMismatch,
		},
	}
}

func openTestPackfile(t *testing.T, objectCache cache.Object, tc decodeCase) *Packfile {
	t.Helper()

	pack, offsets := buildTestPack(t, tc.objects...)
	writer := new(idxfile.Writer)
	for i, hash := range tc.hashes {
		writer.Add(hash, uint64(offsets[i]), 0)
	}
	require.NoError(t, writer.OnFooter(plumbing.ZeroHash))
	index, err := writer.Index()
	require.NoError(t, err)

	fs := memfs.New()
	require.NoError(t, util.WriteFile(fs, "test.pack", pack[:len(pack)-sha1.Size-tc.cut], 0o644))
	file, err := fs.Open("test.pack")
	require.NoError(t, err)

	return NewPackfileWithCache(index, fs, file, objectCache, smallObjectThreshold)
}

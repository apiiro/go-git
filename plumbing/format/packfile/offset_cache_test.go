package packfile_test

import (
	"bytes"
	"fmt"
	"hash/adler32"
	"io"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/memfs"
	"github.com/go-git/go-billy/v5/util"
	fixtures "github.com/go-git/go-git-fixtures/v4"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/idxfile"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/hash"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

type blobChain struct {
	pack   []byte
	links  []packfile.ChainLink
	hashes []plumbing.Hash
}

func newBlobChain(t *testing.T, seed string, size int, types ...plumbing.ObjectType) blobChain {
	t.Helper()

	var content bytes.Buffer
	for i := 0; content.Len() < size; i++ {
		fmt.Fprintf(&content, "%s line %d of the chain\n", seed, i)
	}

	var links []packfile.ChainLink
	for i, typ := range append([]plumbing.ObjectType{plumbing.BlobObject}, types...) {
		fmt.Fprintf(&content, "%s link %d\n", seed, i)
		links = append(links, packfile.ChainLink{Type: typ, Content: bytes.Clone(content.Bytes())})
	}

	return buildBlobChain(t, links...)
}

func buildBlobChain(t *testing.T, links ...packfile.ChainLink) blobChain {
	t.Helper()

	chain := blobChain{links: links, pack: packfile.BuildChainPack(t, links...)}
	for _, link := range links {
		chain.hashes = append(chain.hashes, plumbing.ComputeHash(plumbing.BlobObject, link.Content))
	}

	return chain
}

func ofsChain(depth int) []plumbing.ObjectType {
	return slices.Repeat([]plumbing.ObjectType{plumbing.OFSDeltaObject}, depth)
}

func indexOf(t *testing.T, pack []byte, hashes []plumbing.Hash) *idxfile.MemoryIndex {
	t.Helper()

	writer := new(idxfile.Writer)
	require.NoError(t, writer.OnHeader(uint32(len(hashes))))
	for i, offset := range packfile.EntryOffsets(t, pack) {
		if hashes[i].IsZero() {
			continue
		}
		require.NoError(t, writer.OnInflatedObjectContent(hashes[i], offset, 0, nil))
	}
	require.NoError(t, writer.OnFooter(plumbing.Hash(pack[len(pack)-hash.Size:])))

	index, err := writer.Index()
	require.NoError(t, err)

	return index
}

func packOnDisk(t *testing.T, fs billy.Filesystem, pack []byte) billy.File {
	t.Helper()

	name := plumbing.Hash(pack[len(pack)-hash.Size:]).String() + ".pack"
	require.NoError(t, util.WriteFile(fs, name, pack, 0o600))
	file, err := fs.Open(name)
	require.NoError(t, err)

	return file
}

type seekCounter struct {
	billy.Filesystem
	seeks               map[int64]int
	opens, trailerReads int
}

func newSeekCounter(fs billy.Filesystem) *seekCounter {
	return &seekCounter{Filesystem: fs, seeks: map[int64]int{}}
}

func (c *seekCounter) Open(name string) (billy.File, error) {
	file, err := c.Filesystem.Open(name)
	if err != nil || !strings.HasSuffix(name, ".pack") {
		return file, err
	}
	c.opens++

	return &seekCountingFile{file, c}, nil
}

type seekCountingFile struct {
	billy.File
	counter *seekCounter
}

func (f *seekCountingFile) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		f.counter.seeks[offset]++
	case io.SeekEnd:
		f.counter.trailerReads++
	}

	return f.File.Seek(offset, whence)
}

func (c *seekCounter) requireOneDecodeEach(t *testing.T, offsets []int64) {
	t.Helper()

	for i, offset := range offsets {
		require.LessOrEqual(t, c.seeks[offset], 1, "entry %d was decoded again", i)
	}
}

func storedPack(t *testing.T, pack []byte) billy.Filesystem {
	t.Helper()

	fs := memfs.New()
	writer, err := filesystem.NewStorage(fs, cache.NewObjectLRUDefault()).PackfileWriter()
	require.NoError(t, err)
	_, err = writer.Write(pack)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	return fs
}

type thirdPartyCache struct{ cache.Object }

type forgetfulCache struct{}

func (forgetfulCache) Put(plumbing.EncodedObject) {}

func (forgetfulCache) Get(plumbing.Hash) (plumbing.EncodedObject, bool) { return nil, false }

func (forgetfulCache) Clear() {}

func readAll(t *testing.T, obj plumbing.EncodedObject) []byte {
	t.Helper()

	reader, err := obj.Reader()
	require.NoError(t, err)
	content, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())

	return content
}

func requireObject(t *testing.T, obj plumbing.EncodedObject, typ plumbing.ObjectType, content []byte) {
	t.Helper()

	require.Equal(t, typ, obj.Type())
	require.Equal(t, int64(len(content)), obj.Size())
	require.True(t, bytes.Equal(content, readAll(t, obj)), "content differs")
	require.Equal(t, plumbing.ComputeHash(typ, content), obj.Hash())
}

type noReverseLookup struct {
	idxfile.Index
	t *testing.T
}

func (i noReverseLookup) FindHash(int64) (plumbing.Hash, error) {
	i.t.Error("reverse lookup ran")
	return plumbing.ZeroHash, plumbing.ErrObjectNotFound
}

func TestPackfileGetNeverRunsReverseLookup(t *testing.T) {
	large := newBlobChain(t, "large", 40*1024,
		plumbing.OFSDeltaObject, plumbing.OFSDeltaObject, plumbing.REFDeltaObject, plumbing.OFSDeltaObject)

	type indexedPack struct {
		index *idxfile.MemoryIndex
		pack  []byte
	}
	packs := map[string]indexedPack{"large chain": {indexOf(t, large.pack, large.hashes), large.pack}}
	for _, tag := range []string{"ofs-delta", "ref-delta"} {
		fixture := fixtures.Basic().ByTag(tag).One()
		index := idxfile.NewMemoryIndex()
		require.NoError(t, idxfile.NewDecoder(fixture.Idx()).Decode(index))
		data, err := io.ReadAll(fixture.Packfile())
		require.NoError(t, err)
		packs[tag] = indexedPack{index, data}
	}

	for name, subject := range packs {
		for _, threshold := range []int64{0, 1} {
			for _, onDisk := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/threshold %d/fs %t", name, threshold, onDisk), func(t *testing.T) {
					fs := memfs.New()
					file := packOnDisk(t, fs, subject.pack)
					if !onDisk {
						fs = nil
					}
					p := packfile.NewPackfile(noReverseLookup{subject.index, t}, fs, file, threshold)

					entries, err := subject.index.Entries()
					require.NoError(t, err)
					for {
						entry, err := entries.Next()
						if err == io.EOF {
							break
						}
						require.NoError(t, err)

						obj, err := p.Get(entry.Hash)
						require.NoError(t, err)
						content := readAll(t, obj)
						require.Equal(t, entry.Hash, plumbing.ComputeHash(obj.Type(), content))
						require.Equal(t, int64(len(content)), obj.Size())
					}
				})
			}
		}
	}
}

func TestFirstReadAllocationDoesNotGrowWithIndex(t *testing.T) {
	firstReadBytes := func(entries int) uint64 {
		root := bytes.Repeat([]byte("first read allocation\n"), 20)
		top := append(bytes.Clone(root), "top\n"...)
		links := []packfile.ChainLink{
			{Type: plumbing.BlobObject, Content: root},
			{Type: plumbing.OFSDeltaObject, Content: top},
		}
		for i := len(links); i < entries; i++ {
			links = append(links, packfile.ChainLink{Type: plumbing.BlobObject, Content: fmt.Appendf(nil, "filler %d", i)})
		}
		chain := buildBlobChain(t, links...)
		index := indexOf(t, chain.pack, chain.hashes)
		file := packOnDisk(t, memfs.New(), chain.pack)

		read := func(index idxfile.Index) uint64 {
			p := packfile.NewPackfileWithCache(index, nil, file, cache.NewObjectLRUDefault(), 0)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := p.Get(chain.hashes[1])
			runtime.ReadMemStats(&after)
			require.NoError(t, err)
			return after.TotalAlloc - before.TotalAlloc
		}
		read(indexOf(t, chain.pack, chain.hashes))

		return read(index)
	}

	const small, large = 100, 20000
	require.Less(t, int64(firstReadBytes(large))-int64(firstReadBytes(small)), int64((large-small)*hash.Size))
}

func TestReadByHashMatchesBuiltContent(t *testing.T) {
	types := []plumbing.ObjectType{
		plumbing.OFSDeltaObject, plumbing.OFSDeltaObject, plumbing.REFDeltaObject,
		plumbing.OFSDeltaObject, plumbing.REFDeltaObject, plumbing.OFSDeltaObject,
	}
	for name, size := range map[string]int{"below 16KiB": 1024, "above 16KiB": 40 * 1024, "around 16KiB": 16*1024 - 60} {
		chain := newBlobChain(t, name, size, types...)
		fs := storedPack(t, chain.pack)

		inIndexOrder := make([]int, len(chain.links))
		for i := range inIndexOrder {
			inIndexOrder[i] = i
		}
		slices.SortFunc(inIndexOrder, func(a, b int) int {
			return bytes.Compare(chain.hashes[a][:], chain.hashes[b][:])
		})
		offsetOrder := slices.Sorted(slices.Values(inIndexOrder))
		reverse := slices.Clone(offsetOrder)
		slices.Reverse(reverse)

		for order, sequence := range map[string][]int{"index": inIndexOrder, "offset": offsetOrder, "reverse": reverse} {
			for _, keep := range []bool{true, false} {
				t.Run(fmt.Sprintf("storage/%s/%s/keep %t", name, order, keep), func(t *testing.T) {
					storage := filesystem.NewStorageWithOptions(fs, cache.NewObjectLRUDefault(), filesystem.Options{KeepDescriptors: keep})
					defer func() { require.NoError(t, storage.Close()) }()

					for range 2 {
						for _, i := range sequence {
							obj, err := storage.EncodedObject(plumbing.AnyObject, chain.hashes[i])
							require.NoError(t, err)
							requireObject(t, obj, plumbing.BlobObject, chain.links[i].Content)
							size, err := storage.EncodedObjectSize(chain.hashes[i])
							require.NoError(t, err)
							require.Equal(t, int64(len(chain.links[i].Content)), size)
						}
					}
				})
			}

			t.Run(fmt.Sprintf("packfile/%s/%s", name, order), func(t *testing.T) {
				counter := newSeekCounter(memfs.New())
				p := packfile.NewPackfileWithCache(indexOf(t, chain.pack, chain.hashes), nil,
					packOnDisk(t, counter, chain.pack), cache.NewObjectLRUDefault(), 0)
				for range 2 {
					for _, i := range sequence {
						obj, err := p.Get(chain.hashes[i])
						require.NoError(t, err)
						requireObject(t, obj, plumbing.BlobObject, chain.links[i].Content)
						require.IsType(t, &plumbing.MemoryObject{}, obj)
					}
				}
				counter.requireOneDecodeEach(t, packfile.EntryOffsets(t, chain.pack))
			})
		}
	}
}

func TestThinPackResolvesThroughStorage(t *testing.T) {
	base := fixtures.ByURL("https://github.com/spinnaker/spinnaker.git").One()
	thin := fixtures.ByTag("thinpack").One()

	storage := filesystem.NewStorage(memfs.New(), cache.NewObjectLRUDefault())
	writer, err := storage.PackfileWriter()
	require.NoError(t, err)
	_, err = io.Copy(writer, base.Packfile())
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	storage.Reindex()

	observed := new(idxfile.Writer)
	parser, err := packfile.NewParserWithStorage(packfile.NewScanner(thin.Packfile()), storage, observed)
	require.NoError(t, err)
	_, err = parser.Parse()
	require.NoError(t, err)

	index, err := observed.Index()
	require.NoError(t, err)
	found, err := index.Contains(plumbing.NewHash(thin.Head))
	require.NoError(t, err)
	require.True(t, found)

	entries, err := index.Entries()
	require.NoError(t, err)
	for {
		entry, err := entries.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)

		obj, err := storage.EncodedObject(plumbing.AnyObject, entry.Hash)
		require.NoError(t, err)
		content := readAll(t, obj)
		require.Equal(t, entry.Hash, plumbing.ComputeHash(obj.Type(), content))
	}
}

func TestObjectCacheOnlyHoldsContentHashes(t *testing.T) {
	chain := newBlobChain(t, "puts", 1024,
		plumbing.OFSDeltaObject, plumbing.REFDeltaObject, plumbing.OFSDeltaObject)

	fs := memfs.New()
	recorder := &packfile.PutRecorder{Object: cache.NewObjectLRUDefault()}
	p := packfile.NewPackfileWithCache(indexOf(t, chain.pack, chain.hashes), fs, packOnDisk(t, fs, chain.pack), recorder, 0)

	obj, err := p.Get(chain.hashes[3])
	require.NoError(t, err)
	requireObject(t, obj, plumbing.BlobObject, chain.links[3].Content)
	decodedAsBase, err := p.Get(chain.hashes[2])
	require.NoError(t, err)
	requireObject(t, decodedAsBase, plumbing.BlobObject, chain.links[2].Content)

	var keys []plumbing.Hash
	for _, put := range recorder.Puts {
		require.Equal(t, plumbing.ComputeHash(put.Type(), readAll(t, put)), put.Hash())
		keys = append(keys, put.Hash())
	}
	require.ElementsMatch(t, []plumbing.Hash{chain.hashes[1], chain.hashes[3]}, keys)
}

func TestDeltaChainIsDecodedOnce(t *testing.T) {
	chain := newBlobChain(t, "once", 1024, ofsChain(50)...)
	fs := storedPack(t, chain.pack)
	offsets := packfile.EntryOffsets(t, chain.pack)

	ascending := make([]int, len(chain.links))
	for i := range ascending {
		ascending[i] = i
	}
	descending := slices.Clone(ascending)
	slices.Reverse(descending)

	caches := map[string]func() cache.Object{
		"object LRU":  func() cache.Object { return cache.NewObjectLRUDefault() },
		"third party": func() cache.Object { return thirdPartyCache{cache.NewObjectLRUDefault()} },
	}
	for cacheName, newCache := range caches {
		for order, sequence := range map[string][]int{"ascending": ascending, "descending": descending} {
			for _, keep := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/keep %t", cacheName, order, keep), func(t *testing.T) {
					counter := newSeekCounter(fs)
					storage := filesystem.NewStorageWithOptions(counter, newCache(), filesystem.Options{KeepDescriptors: keep})
					defer func() { require.NoError(t, storage.Close()) }()

					for _, i := range sequence {
						obj, err := storage.EncodedObject(plumbing.AnyObject, chain.hashes[i])
						require.NoError(t, err)
						requireObject(t, obj, plumbing.BlobObject, chain.links[i].Content)
					}
					counter.requireOneDecodeEach(t, offsets)
				})
			}
		}
	}

	t.Run("storages sharing a cache", func(t *testing.T) {
		counter := newSeekCounter(fs)
		shared := cache.NewObjectLRUDefault()
		for _, i := range []int{len(chain.links) - 1, 1} {
			obj, err := filesystem.NewStorage(counter, shared).EncodedObject(plumbing.AnyObject, chain.hashes[i])
			require.NoError(t, err)
			requireObject(t, obj, plumbing.BlobObject, chain.links[i].Content)
		}
		counter.requireOneDecodeEach(t, offsets)
	})

	t.Run("iterator over a cache filled by another packfile", func(t *testing.T) {
		counter := newSeekCounter(memfs.New())
		packOnDisk(t, counter.Filesystem, chain.pack)
		index := indexOf(t, chain.pack, chain.hashes)
		shared := cache.NewObjectLRUDefault()
		open := func() *packfile.Packfile {
			file, err := counter.Open(plumbing.Hash(index.PackfileChecksum).String() + ".pack")
			require.NoError(t, err)
			return packfile.NewPackfileWithCache(index, nil, file, shared, 0)
		}
		_, err := open().Get(chain.hashes[len(chain.links)-1])
		require.NoError(t, err)

		iter, err := open().GetByType(plumbing.BlobObject)
		require.NoError(t, err)
		var seen []plumbing.Hash
		require.NoError(t, iter.ForEach(func(o plumbing.EncodedObject) error {
			seen = append(seen, o.Hash())
			return nil
		}))
		require.Equal(t, chain.hashes, seen)
		counter.requireOneDecodeEach(t, offsets)
	})
}

func TestFSObjectReaderReusesAnEntryDecodedAsBase(t *testing.T) {
	chain := buildBlobChain(t,
		packfile.ChainLink{Type: plumbing.BlobObject, Content: bytes.Repeat([]byte("large base of a small delta\n"), 1000)},
		packfile.ChainLink{Type: plumbing.OFSDeltaObject, Content: bytes.Repeat([]byte("large base of a small delta\n"), 10)})

	for _, threshold := range []int64{0, 1} {
		t.Run(fmt.Sprintf("threshold %d", threshold), func(t *testing.T) {
			counter := newSeekCounter(storedPack(t, chain.pack))
			objects := cache.NewObjectLRUDefault()
			storage := filesystem.NewStorageWithOptions(counter, objects,
				filesystem.Options{LargeObjectThreshold: threshold})

			base, err := storage.EncodedObject(plumbing.AnyObject, chain.hashes[0])
			require.NoError(t, err)
			require.IsType(t, &packfile.FSObject{}, base)
			top, err := filesystem.NewStorage(counter, objects).EncodedObject(plumbing.AnyObject, chain.hashes[1])
			require.NoError(t, err)
			requireObject(t, top, plumbing.BlobObject, chain.links[1].Content)

			clear(counter.seeks)
			requireObject(t, base, plumbing.BlobObject, chain.links[0].Content)
			require.Empty(t, counter.seeks)
		})
	}
}

func TestSamePackOffsetInTwoPacksStaysSeparate(t *testing.T) {
	shared := cache.NewObjectLRUDefault()
	chains := []blobChain{
		newBlobChain(t, "first", 1024, plumbing.OFSDeltaObject),
		newBlobChain(t, "other", 1024, plumbing.OFSDeltaObject),
	}
	require.Equal(t, packfile.EntryOffsets(t, chains[0].pack)[0], packfile.EntryOffsets(t, chains[1].pack)[0])

	for _, chain := range chains {
		storage := filesystem.NewStorage(storedPack(t, chain.pack), shared)
		obj, err := storage.EncodedObject(plumbing.AnyObject, chain.hashes[1])
		require.NoError(t, err)
		requireObject(t, obj, plumbing.BlobObject, chain.links[1].Content)
	}
}

func TestFailedDecodeIsNotKeptByOffset(t *testing.T) {
	root := bytes.Repeat([]byte("failed decode root\n"), 20)
	middle := append(bytes.Clone(root), "middle\n"...)
	broken := packfile.DiffDelta(append(bytes.Clone(root), "other length"...), middle)
	chain := buildBlobChain(t,
		packfile.ChainLink{Type: plumbing.BlobObject, Content: root},
		packfile.ChainLink{Type: plumbing.OFSDeltaObject, Content: middle, Delta: broken},
		packfile.ChainLink{Type: plumbing.OFSDeltaObject, Content: append(bytes.Clone(middle), "top\n"...)},
		packfile.ChainLink{Type: plumbing.BlobObject, Content: []byte("damaged checksum")})
	chain.pack[len(chain.pack)-hash.Size-1] ^= 0xff

	for name, subject := range map[string]struct {
		onDisk bool
		read   int
		broken int
	}{
		"small delta":    {true, 1, 1},
		"memory delta":   {false, 1, 1},
		"base by offset": {true, 2, 1},
		"regular object": {false, 3, 3},
	} {
		t.Run(name, func(t *testing.T) {
			index := indexOf(t, chain.pack, chain.hashes)
			fs := memfs.New()
			file := packOnDisk(t, fs, chain.pack)
			if !subject.onDisk {
				fs = nil
			}
			objects := cache.WithOffsets(forgetfulCache{})
			p := packfile.NewPackfileWithCache(index, fs, file, objects, 0)

			_, first := p.Get(chain.hashes[subject.read])
			require.Error(t, first)
			_, second := p.Get(chain.hashes[subject.read])
			require.Equal(t, first, second)

			_, kept := objects.GetByOffset(index.PackfileChecksum, packfile.EntryOffsets(t, chain.pack)[0])
			require.Equal(t, subject.read != 3, kept)
			broken, err := index.FindOffset(chain.hashes[subject.broken])
			require.NoError(t, err)
			_, kept = objects.GetByOffset(index.PackfileChecksum, broken)
			require.False(t, kept)
		})
	}
}

func TestMisplacedBaseIsRejected(t *testing.T) {
	type misplaced struct {
		skew  int64
		links []packfile.ChainLink
	}
	cases := map[string]misplaced{}

	for _, typ := range []plumbing.ObjectType{
		plumbing.CommitObject, plumbing.TreeObject, plumbing.BlobObject, plumbing.TagObject,
	} {
		base := bytes.Repeat([]byte("misplaced base\n"), 100)[:int(typ)<<8|0x54]
		cases["inside the header as a "+typ.String()] = misplaced{1, []packfile.ChainLink{
			{Type: plumbing.BlobObject, Content: base},
			{Type: plumbing.OFSDeltaObject, Content: append(bytes.Clone(base), "top\n"...)},
		}}
	}

	var filler []byte
	for i := 0; ; i++ {
		filler = fmt.Appendf(nil, "filler %d", i)
		if last := byte(adler32.Checksum(filler)); last >= 0x90 && last < 0xd0 {
			break
		}
	}
	cases["one byte before an empty entry"] = misplaced{-1, []packfile.ChainLink{
		{Type: plumbing.BlobObject, Content: filler},
		{Type: plumbing.BlobObject, Content: []byte{}},
		{Type: plumbing.OFSDeltaObject, Content: []byte("top\n")},
	}}

	for name, subject := range cases {
		for _, onDisk := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/fs %t", name, onDisk), func(t *testing.T) {
				links := slices.Clone(subject.links)
				last := len(links) - 1
				offsets := packfile.EntryOffsets(t, packfile.BuildChainPack(t, links...))
				target := offsets[last-1] + subject.skew
				links[last].Distance = offsets[last] - target
				chain := buildBlobChain(t, links...)

				index := indexOf(t, chain.pack, chain.hashes)
				fs := memfs.New()
				file := packOnDisk(t, fs, chain.pack)
				if !onDisk {
					fs = nil
				}
				objects := cache.NewObjectLRUDefault()
				p := packfile.NewPackfileWithCache(index, fs, file, objects, 0)

				for range 2 {
					_, err := p.Get(chain.hashes[last])
					require.ErrorIs(t, err, packfile.ErrInflatedSizeMismatch)
				}
				_, kept := objects.GetByOffset(index.PackfileChecksum, target)
				require.False(t, kept)
			})
		}
	}
}

func TestReferenceDeltaCycleIsRejected(t *testing.T) {
	for name, repeat := range map[string]int{"below 16KiB": 1, "above 16KiB": 2000} {
		content := bytes.Repeat([]byte("delta cycle\n"), repeat)
		chain := buildBlobChain(t,
			packfile.ChainLink{Type: plumbing.REFDeltaObject, Content: content},
			packfile.ChainLink{Type: plumbing.OFSDeltaObject, Content: append(bytes.Clone(content), "top\n"...)})
		cycle := packfile.ErrInvalidObject.AddDetails("reference delta cycle at %s", chain.hashes[1]).Error()

		for indexed, hashes := range map[string][]plumbing.Hash{
			"both indexed":      chain.hashes,
			"first not indexed": {plumbing.ZeroHash, chain.hashes[1]},
		} {
			for _, onDisk := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/fs %t", name, indexed, onDisk), func(t *testing.T) {
					fs := memfs.New()
					file := packOnDisk(t, fs, chain.pack)
					if !onDisk {
						fs = nil
					}
					p := packfile.NewPackfile(indexOf(t, chain.pack, hashes), fs, file, 0)

					for range 2 {
						_, err := p.Get(chain.hashes[1])
						require.EqualError(t, err, cycle)
					}

					iter, err := p.GetByType(plumbing.BlobObject)
					require.NoError(t, err)
					err = iter.ForEach(func(plumbing.EncodedObject) error { return nil })
					require.EqualError(t, err, cycle)
				})
			}
		}
	}
}

func TestBaseWithWrongLengthIsRejectedInEitherReadOrder(t *testing.T) {
	for name, content := range map[string][]byte{"with content": []byte("wrong length base\n"), "empty": {}} {
		chain := buildBlobChain(t,
			packfile.ChainLink{Type: plumbing.BlobObject, Content: content},
			packfile.ChainLink{Type: plumbing.OFSDeltaObject, Content: append(bytes.Clone(content), "top\n"...)})
		index := indexOf(t, chain.pack, chain.hashes)
		chain.pack[packfile.EntryOffsets(t, chain.pack)[0]]++

		for _, onDisk := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/fs %t", name, onDisk), func(t *testing.T) {
				open := func() *packfile.Packfile {
					fs := memfs.New()
					file := packOnDisk(t, fs, chain.pack)
					if !onDisk {
						fs = nil
					}
					return packfile.NewPackfile(index, fs, file, 0)
				}

				_, err := open().Get(chain.hashes[1])
				require.ErrorIs(t, err, packfile.ErrInflatedSizeMismatch)

				p := open()
				base, err := p.Get(chain.hashes[0])
				require.NoError(t, err)
				require.Equal(t, content, readAll(t, base))
				_, err = p.Get(chain.hashes[1])
				require.ErrorIs(t, err, packfile.ErrInflatedSizeMismatch)
			})
		}
	}
}

func TestBaseReadByHashStaysCachedByOffset(t *testing.T) {
	chain := newBlobChain(t, "kept", 4*1024, ofsChain(6)...)
	leaf := len(chain.links) - 1
	base, size := leaf-1, len(chain.links[leaf].Content)
	chain = buildBlobChain(t, append(chain.links,
		packfile.ChainLink{Type: plumbing.BlobObject, Content: bytes.Repeat([]byte("x"), size)},
		packfile.ChainLink{Type: plumbing.BlobObject, Content: bytes.Repeat([]byte("y"), size)})...)

	counter := newSeekCounter(storedPack(t, chain.pack))
	storage := filesystem.NewStorage(counter, cache.NewObjectLRU(cache.FileSize(4*size)))
	for _, i := range []int{base, leaf + 1, base, leaf + 2, base, leaf} {
		obj, err := storage.EncodedObject(plumbing.AnyObject, chain.hashes[i])
		require.NoError(t, err)
		requireObject(t, obj, plumbing.BlobObject, chain.links[i].Content)
	}
	counter.requireOneDecodeEach(t, packfile.EntryOffsets(t, chain.pack))
}

func TestBaseLargerThanHalfTheCacheIsDecodedOnce(t *testing.T) {
	base := bytes.Repeat([]byte("base of three children\n"), 400)[:8*1024]
	links := []packfile.ChainLink{{Type: plumbing.BlobObject, Content: base}}
	for i := range 3 {
		child := base[:100+i]
		links = append(links, packfile.ChainLink{
			Type:    plumbing.OFSDeltaObject,
			Content: child,
			Delta:   packfile.DiffDelta(base, child),
		})
		offsets := packfile.EntryOffsets(t, packfile.BuildChainPack(t, links...))
		links[len(links)-1].Distance = offsets[len(offsets)-1] - offsets[0]
	}
	chain := buildBlobChain(t, links...)

	counter := newSeekCounter(storedPack(t, chain.pack))
	storage := filesystem.NewStorage(counter, cache.NewObjectLRU(12*cache.KiByte))
	for _, i := range []int{0, 1, 0, 2, 0, 3} {
		obj, err := storage.EncodedObject(plumbing.AnyObject, chain.hashes[i])
		require.NoError(t, err)
		requireObject(t, obj, plumbing.BlobObject, chain.links[i].Content)
	}
	counter.requireOneDecodeEach(t, packfile.EntryOffsets(t, chain.pack))
}

func TestSizeComesFromTheCaches(t *testing.T) {
	chain := newBlobChain(t, "sizes", 1024, plumbing.OFSDeltaObject)
	fs := storedPack(t, chain.pack)

	decodedAsBase := cache.NewObjectLRUDefault()
	_, err := filesystem.NewStorage(fs, decodedAsBase).EncodedObject(plumbing.AnyObject, chain.hashes[1])
	require.NoError(t, err)

	cachedByHash := cache.NewObjectLRUDefault()
	root := &plumbing.MemoryObject{}
	root.SetType(plumbing.BlobObject)
	_, err = root.Write(chain.links[0].Content)
	require.NoError(t, err)
	cachedByHash.Put(root)

	for name, objects := range map[string]cache.Object{"decoded as a base": decodedAsBase, "cached by hash": cachedByHash} {
		t.Run(name, func(t *testing.T) {
			counter := newSeekCounter(fs)
			size, err := filesystem.NewStorage(counter, objects).EncodedObjectSize(chain.hashes[0])
			require.NoError(t, err)
			require.Equal(t, int64(len(chain.links[0].Content)), size)
			require.Zero(t, counter.opens)
		})
	}
}

func TestPackTrailerIsReadOnce(t *testing.T) {
	chain := newBlobChain(t, "trailer", 1024, ofsChain(3)...)
	index := indexOf(t, chain.pack, chain.hashes)
	index.PackfileChecksum = [hash.Size]byte{}

	counter := newSeekCounter(memfs.New())
	p := packfile.NewPackfile(index, nil, packOnDisk(t, counter, chain.pack), 0)
	for range 2 {
		for _, h := range chain.hashes {
			_, err := p.Get(h)
			require.NoError(t, err)
		}
	}
	require.Equal(t, 1, counter.trailerReads)
}

func TestOffsetReadersStillWorkAfterReadsByHash(t *testing.T) {
	chain := newBlobChain(t, "offsets", 1024,
		plumbing.OFSDeltaObject, plumbing.OFSDeltaObject, plumbing.OFSDeltaObject)
	offsets := packfile.EntryOffsets(t, chain.pack)
	storage := filesystem.NewStorageWithOptions(storedPack(t, chain.pack), cache.NewObjectLRUDefault(),
		filesystem.Options{KeepDescriptors: true})
	defer func() { require.NoError(t, storage.Close()) }()

	for i := len(chain.links) - 1; i >= 0; i-- {
		_, err := storage.EncodedObject(plumbing.AnyObject, chain.hashes[i])
		require.NoError(t, err)
	}

	delta, err := storage.DeltaObject(plumbing.AnyObject, chain.hashes[2])
	require.NoError(t, err)
	require.Equal(t, chain.hashes[1], delta.(plumbing.DeltaObject).BaseHash())
	require.Equal(t, chain.hashes[2], delta.(plumbing.DeltaObject).ActualHash())

	p := packfile.NewPackfile(indexOf(t, chain.pack, chain.hashes), nil, packOnDisk(t, memfs.New(), chain.pack), 0)
	for _, h := range chain.hashes {
		_, err := p.Get(h)
		require.NoError(t, err)
	}
	for i, offset := range offsets {
		obj, err := p.GetByOffset(offset)
		require.NoError(t, err)
		requireObject(t, obj, plumbing.BlobObject, chain.links[i].Content)
	}
	_, err = p.GetByOffset(offsets[1] + 1)
	require.ErrorIs(t, err, plumbing.ErrObjectNotFound)
}

func TestConcurrentReadsByHashShareOneCache(t *testing.T) {
	chain := newBlobChain(t, "race", 1024,
		plumbing.OFSDeltaObject, plumbing.OFSDeltaObject, plumbing.OFSDeltaObject)
	index := indexOf(t, chain.pack, chain.hashes)
	fs := memfs.New()
	packOnDisk(t, fs, chain.pack)
	twoObjects := cache.FileSize(2 * len(chain.links[3].Content))

	for name, shared := range map[string]cache.ObjectByOffset{
		"every read hits": cache.WithOffsets(forgetfulCache{}),
		"reads evict":     cache.WithOffsets(cache.NewObjectLRU(twoObjects)),
	} {
		t.Run(name, func(t *testing.T) {
			open := func() *packfile.Packfile {
				file, err := fs.Open(plumbing.Hash(index.PackfileChecksum).String() + ".pack")
				require.NoError(t, err)
				return packfile.NewPackfileWithCache(index, nil, file, shared, 0)
			}
			_, err := open().Get(chain.hashes[3])
			require.NoError(t, err)

			var wg sync.WaitGroup
			for worker := range 8 {
				p, i := open(), worker%len(chain.links)
				wg.Add(1)
				go func() {
					defer wg.Done()
					for range 50 {
						obj, err := p.Get(chain.hashes[i])
						if err != nil || obj.Hash() != chain.hashes[i] || obj.Size() != int64(len(chain.links[i].Content)) {
							t.Errorf("read %d: %v", i, err)
							return
						}
						reader, err := obj.Reader()
						if err != nil {
							t.Errorf("open %d: %v", i, err)
							return
						}
						content, err := io.ReadAll(reader)
						if err != nil || !bytes.Equal(content, chain.links[i].Content) {
							t.Errorf("content of %d differs: %v", i, err)
							return
						}
					}
				}()
			}
			wg.Wait()
		})
	}
}

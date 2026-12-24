package packfile_test

import (
	"bytes"
	"fmt"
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

	chain := blobChain{}
	for i, typ := range append([]plumbing.ObjectType{plumbing.BlobObject}, types...) {
		fmt.Fprintf(&content, "%s link %d\n", seed, i)
		link := packfile.ChainLink{Type: typ, Content: bytes.Clone(content.Bytes())}
		chain.links = append(chain.links, link)
		chain.hashes = append(chain.hashes, plumbing.ComputeHash(plumbing.BlobObject, link.Content))
	}
	chain.pack = packfile.BuildChainPack(t, chain.links...)

	return chain
}

func ofsChain(depth int) []plumbing.ObjectType {
	return slices.Repeat([]plumbing.ObjectType{plumbing.OFSDeltaObject}, depth)
}

func entryOffsets(t *testing.T, pack []byte) []int64 {
	t.Helper()

	scanner := packfile.NewScanner(bytes.NewReader(pack))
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

func indexOf(t *testing.T, pack []byte, hashes []plumbing.Hash) *idxfile.MemoryIndex {
	t.Helper()

	writer := new(idxfile.Writer)
	require.NoError(t, writer.OnHeader(uint32(len(hashes))))
	for i, offset := range entryOffsets(t, pack) {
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
	seeks map[int64]int
}

func (c *seekCounter) Open(name string) (billy.File, error) {
	file, err := c.Filesystem.Open(name)
	if err != nil || !strings.HasSuffix(name, ".pack") {
		return file, err
	}

	return &seekCountingFile{file, c}, nil
}

type seekCountingFile struct {
	billy.File
	counter *seekCounter
}

func (f *seekCountingFile) Seek(offset int64, whence int) (int64, error) {
	if whence == io.SeekStart {
		f.counter.seeks[offset]++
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

func requireObject(t *testing.T, obj plumbing.EncodedObject, typ plumbing.ObjectType, content []byte) {
	t.Helper()

	require.Equal(t, typ, obj.Type())
	require.Equal(t, int64(len(content)), obj.Size())
	reader, err := obj.Reader()
	require.NoError(t, err)
	got, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.True(t, bytes.Equal(content, got), "content differs")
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
						reader, err := obj.Reader()
						require.NoError(t, err)
						content, err := io.ReadAll(reader)
						require.NoError(t, err)
						require.NoError(t, reader.Close())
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
		hashes := make([]plumbing.Hash, len(links))
		for i, link := range links {
			hashes[i] = plumbing.ComputeHash(plumbing.BlobObject, link.Content)
		}
		pack := packfile.BuildChainPack(t, links...)
		index := indexOf(t, pack, hashes)
		file := packOnDisk(t, memfs.New(), pack)

		read := func(index idxfile.Index) uint64 {
			p := packfile.NewPackfileWithCache(index, nil, file, cache.NewObjectLRUDefault(), 0)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := p.Get(hashes[1])
			runtime.ReadMemStats(&after)
			require.NoError(t, err)
			return after.TotalAlloc - before.TotalAlloc
		}
		read(indexOf(t, pack, hashes))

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
				p := packfile.NewPackfile(indexOf(t, chain.pack, chain.hashes), nil, packOnDisk(t, memfs.New(), chain.pack), 0)
				for range 2 {
					for _, i := range sequence {
						obj, err := p.Get(chain.hashes[i])
						require.NoError(t, err)
						requireObject(t, obj, plumbing.BlobObject, chain.links[i].Content)
					}
				}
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
		reader, err := obj.Reader()
		require.NoError(t, err)
		content, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.Equal(t, entry.Hash, plumbing.ComputeHash(obj.Type(), content))
	}
}

func TestObjectCacheOnlyHoldsContentHashes(t *testing.T) {
	chain := newBlobChain(t, "puts", 1024,
		plumbing.OFSDeltaObject, plumbing.REFDeltaObject, plumbing.OFSDeltaObject)

	fs := memfs.New()
	recorder := &recordingCache{Object: cache.NewObjectLRUDefault()}
	p := packfile.NewPackfileWithCache(indexOf(t, chain.pack, chain.hashes), fs, packOnDisk(t, fs, chain.pack), recorder, 0)

	obj, err := p.Get(chain.hashes[3])
	require.NoError(t, err)
	requireObject(t, obj, plumbing.BlobObject, chain.links[3].Content)

	var keys []plumbing.Hash
	for _, put := range recorder.puts {
		reader, err := put.Reader()
		require.NoError(t, err)
		content, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.Equal(t, plumbing.ComputeHash(put.Type(), content), put.Hash())
		keys = append(keys, put.Hash())
	}
	require.ElementsMatch(t, []plumbing.Hash{chain.hashes[1], chain.hashes[3]}, keys)
}

type recordingCache struct {
	cache.Object
	puts []plumbing.EncodedObject
}

func (c *recordingCache) Put(o plumbing.EncodedObject) {
	c.puts = append(c.puts, o)
	c.Object.Put(o)
}

func TestDeltaChainIsDecodedOnce(t *testing.T) {
	chain := newBlobChain(t, "once", 1024, ofsChain(50)...)
	fs := storedPack(t, chain.pack)
	offsets := entryOffsets(t, chain.pack)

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
					counter := &seekCounter{fs, map[int64]int{}}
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
		counter := &seekCounter{fs, map[int64]int{}}
		shared := cache.NewObjectLRUDefault()
		for _, i := range []int{len(chain.links) - 1, 1} {
			obj, err := filesystem.NewStorage(counter, shared).EncodedObject(plumbing.AnyObject, chain.hashes[i])
			require.NoError(t, err)
			requireObject(t, obj, plumbing.BlobObject, chain.links[i].Content)
		}
		counter.requireOneDecodeEach(t, offsets)
	})

	t.Run("iterator over a cache filled by another packfile", func(t *testing.T) {
		counter := &seekCounter{memfs.New(), map[int64]int{}}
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
	chain := blobChain{links: []packfile.ChainLink{
		{Type: plumbing.BlobObject, Content: bytes.Repeat([]byte("large base of a small delta\n"), 1000)},
		{Type: plumbing.OFSDeltaObject, Content: bytes.Repeat([]byte("large base of a small delta\n"), 10)},
	}}
	for _, link := range chain.links {
		chain.hashes = append(chain.hashes, plumbing.ComputeHash(plumbing.BlobObject, link.Content))
	}
	chain.pack = packfile.BuildChainPack(t, chain.links...)

	for _, threshold := range []int64{0, 1} {
		t.Run(fmt.Sprintf("threshold %d", threshold), func(t *testing.T) {
			counter := &seekCounter{storedPack(t, chain.pack), map[int64]int{}}
			storage := filesystem.NewStorageWithOptions(counter, cache.NewObjectLRUDefault(),
				filesystem.Options{LargeObjectThreshold: threshold})

			base, err := storage.EncodedObject(plumbing.AnyObject, chain.hashes[0])
			require.NoError(t, err)
			require.IsType(t, &packfile.FSObject{}, base)
			top, err := storage.EncodedObject(plumbing.AnyObject, chain.hashes[1])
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
	require.Equal(t, entryOffsets(t, chains[0].pack)[0], entryOffsets(t, chains[1].pack)[0])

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
	links := []packfile.ChainLink{
		{Type: plumbing.BlobObject, Content: root},
		{Type: plumbing.OFSDeltaObject, Content: middle, Delta: broken},
		{Type: plumbing.OFSDeltaObject, Content: append(bytes.Clone(middle), "top\n"...)},
		{Type: plumbing.BlobObject, Content: []byte("damaged checksum")},
	}
	hashes := make([]plumbing.Hash, len(links))
	for i, link := range links {
		hashes[i] = plumbing.ComputeHash(plumbing.BlobObject, link.Content)
	}
	pack := packfile.BuildChainPack(t, links...)
	pack[len(pack)-hash.Size-1] ^= 0xff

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
			index := indexOf(t, pack, hashes)
			fs := memfs.New()
			file := packOnDisk(t, fs, pack)
			if !subject.onDisk {
				fs = nil
			}
			objects := cache.WithOffsets(forgetfulCache{}).(cache.ObjectByOffset)
			p := packfile.NewPackfileWithCache(index, fs, file, objects, 0)

			_, first := p.Get(hashes[subject.read])
			require.Error(t, first)
			_, second := p.Get(hashes[subject.read])
			require.Equal(t, first, second)

			_, kept := objects.GetByOffset(index.PackfileChecksum, entryOffsets(t, pack)[0])
			require.Equal(t, subject.read != 3, kept)
			broken, err := index.FindOffset(hashes[subject.broken])
			require.NoError(t, err)
			_, kept = objects.GetByOffset(index.PackfileChecksum, broken)
			require.False(t, kept)
		})
	}
}

func TestOffsetReadersStillWorkAfterReadsByHash(t *testing.T) {
	chain := newBlobChain(t, "offsets", 1024,
		plumbing.OFSDeltaObject, plumbing.OFSDeltaObject, plumbing.OFSDeltaObject)
	offsets := entryOffsets(t, chain.pack)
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
	shared := cache.WithOffsets(forgetfulCache{})
	fs := memfs.New()
	packOnDisk(t, fs, chain.pack)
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
			}
		}()
	}
	wg.Wait()
}

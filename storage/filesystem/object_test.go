package filesystem

import (
	"bytes"
	"compress/zlib"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-billy/v5/util"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/objfile"
	"github.com/go-git/go-git/v5/storage/filesystem/dotgit"

	fixtures "github.com/go-git/go-git-fixtures/v4"
	. "gopkg.in/check.v1"
)

type FsSuite struct {
	fixtures.Suite
}

var objectTypes = []plumbing.ObjectType{
	plumbing.CommitObject,
	plumbing.TagObject,
	plumbing.TreeObject,
	plumbing.BlobObject,
}

var _ = Suite(&FsSuite{})

func (s *FsSuite) TestGetFromObjectFile(c *C) {
	fs := fixtures.ByTag(".git").ByTag("unpacked").One().DotGit()
	o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())

	expected := plumbing.NewHash("f3dfe29d268303fc6e1bbce268605fc99573406e")
	obj, err := o.EncodedObject(plumbing.AnyObject, expected)
	c.Assert(err, IsNil)
	c.Assert(obj.Hash(), Equals, expected)
}

func (s *FsSuite) TestGetFromPackfile(c *C) {
	fixtures.Basic().ByTag(".git").Test(c, func(f *fixtures.Fixture) {
		fs := f.DotGit()
		o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())

		expected := plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")
		obj, err := o.EncodedObject(plumbing.AnyObject, expected)
		c.Assert(err, IsNil)
		c.Assert(obj.Hash(), Equals, expected)
	})
}

func firstNonMatching(packfileHash string) *fixtures.Fixture {
	for _, fix := range fixtures.ByTag(".git") {
		if fix.PackfileHash != packfileHash {
			return fix
		}
	}
	return nil
}

func (s *FsSuite) TestMismatchIdxFile(c *C) {
	f := fixtures.Basic().ByTag(".git").One()
	fs := f.DotGit()
	o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())

	fix2 := firstNonMatching(f.PackfileHash)
	c.Assert(fix2, NotNil)

	idx, err := fs.OpenFile(fmt.Sprintf("objects/pack/pack-%s.idx", f.PackfileHash), os.O_TRUNC|os.O_WRONLY, 0o600)
	c.Assert(err, IsNil)

	idx2 := fix2.Idx()
	_, err = io.Copy(idx, idx2)
	c.Assert(err, IsNil)

	err = idx.Close()
	c.Assert(err, IsNil)
	err = idx2.Close()
	c.Assert(err, IsNil)

	expected := plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")
	obj, err := o.EncodedObject(plumbing.AnyObject, expected)
	c.Assert(obj, IsNil)
	c.Assert(err, ErrorMatches, "malformed IDX file: packfile mismatch: .*")
}

func (s *FsSuite) TestCorruptIdxFile(c *C) {
	f := fixtures.Basic().ByTag(".git").One()
	fs := f.DotGit()
	o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())

	idxPath := fmt.Sprintf("objects/pack/pack-%s.idx", f.PackfileHash)
	original, err := util.ReadFile(fs, idxPath)
	c.Assert(err, IsNil)
	c.Assert(util.WriteFile(fs, idxPath, []byte("not an index"), 0o600), IsNil)

	valid := plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")
	_, err = o.EncodedObject(plumbing.AnyObject, valid)
	c.Assert(err, ErrorMatches, "malformed IDX file.*")
	_, err = o.EncodedObject(plumbing.AnyObject, valid)
	c.Assert(err, ErrorMatches, "malformed IDX file.*")

	_, err = o.IterEncodedObjects(plumbing.AnyObject)
	c.Assert(err, ErrorMatches, "malformed IDX file.*")

	c.Assert(util.WriteFile(fs, idxPath, original, 0o600), IsNil)
	_, err = o.EncodedObject(plumbing.AnyObject, valid)
	c.Assert(err, IsNil)
}

func (s *FsSuite) TestIdxRemovedAfterListing(c *C) {
	f := fixtures.Basic().ByTag(".git").One()
	fs := f.DotGit()
	dg := dotgit.NewWithOptions(fs, dotgit.Options{ExclusiveAccess: true})
	o := NewObjectStorage(dg, cache.NewObjectLRUDefault())

	packs, err := dg.ObjectPacks()
	c.Assert(err, IsNil)
	c.Assert(packs, HasLen, 1)
	c.Assert(fs.Remove(fmt.Sprintf("objects/pack/pack-%s.idx", f.PackfileHash)), IsNil)

	_, err = o.EncodedObject(plumbing.AnyObject, plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5"))
	c.Assert(err, Equals, dotgit.ErrPackfileNotFound)
	_, err = o.EncodedObject(plumbing.AnyObject, plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5"))
	c.Assert(err, Equals, dotgit.ErrPackfileNotFound)
}

func (s *FsSuite) TestPackWithoutIdx(c *C) {
	f := fixtures.Basic().ByTag(".git").One()
	orphan := fixtures.ByTag("packfile").ByTag("standalone").One()
	valid := plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")
	orphaned := plumbing.NewHash("a771b1e94141480861332fd0e4684d33071306c6")

	for _, exclusive := range []bool{false, true} {
		fs := f.DotGit()
		copyFile(c, filepath.Join(fs.Root(), "objects", "pack"),
			fmt.Sprintf("pack-%s.pack", orphan.PackfileHash), orphan.Packfile())
		o := NewObjectStorage(dotgit.NewWithOptions(fs, dotgit.Options{ExclusiveAccess: exclusive}), cache.NewObjectLRUDefault())

		obj, err := o.EncodedObject(plumbing.AnyObject, valid)
		c.Assert(err, IsNil)
		c.Assert(obj.Hash(), Equals, valid)
		_, err = o.EncodedObjectSize(valid)
		c.Assert(err, IsNil)
		hashes, err := o.HashesWithPrefix(valid[:8])
		c.Assert(err, IsNil)
		c.Assert(hashes, DeepEquals, []plumbing.Hash{valid})

		_, err = o.EncodedObject(plumbing.AnyObject, orphaned)
		c.Assert(err, Equals, plumbing.ErrObjectNotFound)

		iter, err := o.IterEncodedObjects(plumbing.AnyObject)
		c.Assert(err, IsNil)
		var count int32
		err = iter.ForEach(func(plumbing.EncodedObject) error {
			count++
			return nil
		})
		c.Assert(err, IsNil)
		c.Assert(count, Equals, f.ObjectsCount)

		w, err := o.PackfileWriter()
		c.Assert(err, IsNil)
		_, err = io.Copy(w, orphan.Packfile())
		c.Assert(err, IsNil)
		c.Assert(w.Close(), IsNil)

		obj, err = o.EncodedObject(plumbing.AnyObject, orphaned)
		c.Assert(err, IsNil)
		c.Assert(obj.Hash(), Equals, orphaned)
	}
}

func (s *FsSuite) TestIterPackCompletedAfterIndexLoad(c *C) {
	f := fixtures.Basic().ByTag(".git").One()
	late := fixtures.ByTag("packfile").ByTag("standalone").One()
	orphaned := plumbing.NewHash("a771b1e94141480861332fd0e4684d33071306c6")

	fs := f.DotGit()
	packDir := filepath.Join(fs.Root(), "objects", "pack")
	copyFile(c, packDir, fmt.Sprintf("pack-%s.pack", late.PackfileHash), late.Packfile())
	o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())
	c.Assert(o.HasEncodedObject(orphaned), Equals, plumbing.ErrObjectNotFound)
	c.Assert(o.HasEncodedObject(plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")), IsNil)

	copyFile(c, packDir, fmt.Sprintf("pack-%s.idx", late.PackfileHash), late.Idx())
	iter, err := o.IterEncodedObjects(plumbing.AnyObject)
	c.Assert(err, IsNil)
	c.Assert(countObjects(c, iter), Equals, int64(f.ObjectsCount))
	c.Assert(o.index, HasLen, 1)
	_, err = o.EncodedObject(plumbing.AnyObject, orphaned)
	c.Assert(err, Equals, plumbing.ErrObjectNotFound)

	iter, err = o.IterEncodedObjects(plumbing.AnyObject)
	c.Assert(err, IsNil)
	o.Reindex()
	c.Assert(countObjects(c, iter), Equals, int64(f.ObjectsCount))

	_, err = o.EncodedObject(plumbing.AnyObject, orphaned)
	c.Assert(err, IsNil)
	lateCount, err := o.index[plumbing.NewHash(late.PackfileHash)].Count()
	c.Assert(err, IsNil)
	iter, err = o.IterEncodedObjects(plumbing.AnyObject)
	c.Assert(err, IsNil)
	c.Assert(countObjects(c, iter), Equals, int64(f.ObjectsCount)+lateCount)
}

func (s *FsSuite) TestIterPackWrittenAfterBuild(c *C) {
	f := fixtures.Basic().ByTag(".git").One()
	written := fixtures.ByTag("packfile").ByTag("standalone").One()
	o := NewObjectStorage(dotgit.New(f.DotGit()), cache.NewObjectLRUDefault())

	before, err := o.IterEncodedObjects(plumbing.AnyObject)
	c.Assert(err, IsNil)

	w, err := o.PackfileWriter()
	c.Assert(err, IsNil)
	_, err = io.Copy(w, written.Packfile())
	c.Assert(err, IsNil)
	c.Assert(w.Close(), IsNil)

	c.Assert(countObjects(c, before), Equals, int64(f.ObjectsCount))

	writtenCount, err := o.index[plumbing.NewHash(written.PackfileHash)].Count()
	c.Assert(err, IsNil)
	after, err := o.IterEncodedObjects(plumbing.AnyObject)
	c.Assert(err, IsNil)
	c.Assert(countObjects(c, after), Equals, int64(f.ObjectsCount)+writtenCount)
}

func (s *FsSuite) TestDeleteOldObjectPackAndIndex(c *C) {
	f := fixtures.Basic().ByTag(".git").One()
	o := NewObjectStorage(dotgit.New(f.DotGit()), cache.NewObjectLRUDefault())
	pack := plumbing.NewHash(f.PackfileHash)
	valid := plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")

	_, err := o.EncodedObject(plumbing.AnyObject, valid)
	c.Assert(err, IsNil)

	c.Assert(o.DeleteOldObjectPackAndIndex(pack, time.Unix(0, 1)), IsNil)
	_, err = o.EncodedObject(plumbing.AnyObject, valid)
	c.Assert(err, IsNil)

	c.Assert(o.DeleteOldObjectPackAndIndex(pack, time.Time{}), IsNil)
	_, err = o.EncodedObject(plumbing.AnyObject, valid)
	c.Assert(err, Equals, plumbing.ErrObjectNotFound)
}

func (s *FsSuite) TestDeleteOldObjectPackAndIndexIdxRemovalFails(c *C) {
	f := fixtures.Basic().ByTag(".git").One()
	fs := f.DotGit()
	o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())
	valid := plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")

	_, err := o.EncodedObject(plumbing.AnyObject, valid)
	c.Assert(err, IsNil)

	idxPath := fmt.Sprintf("objects/pack/pack-%s.idx", f.PackfileHash)
	c.Assert(fs.Remove(idxPath), IsNil)
	c.Assert(util.WriteFile(fs, fs.Join(idxPath, "file"), nil, 0o600), IsNil)

	c.Assert(o.DeleteOldObjectPackAndIndex(plumbing.NewHash(f.PackfileHash), time.Time{}), NotNil)
	_, err = o.EncodedObject(plumbing.AnyObject, valid)
	c.Assert(err, Equals, plumbing.ErrObjectNotFound)

	iter, err := o.IterEncodedObjects(plumbing.AnyObject)
	c.Assert(err, IsNil)
	c.Assert(countObjects(c, iter), Equals, int64(0))
}

func (s *FsSuite) TestIterAfterFailedPackWrite(c *C) {
	f := fixtures.Basic().ByTag(".git").One()
	written := fixtures.ByTag("packfile").ByTag("standalone").One()
	fs := f.DotGit()
	o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())
	c.Assert(fs.MkdirAll(fmt.Sprintf("objects/pack/pack-%s.idx", written.PackfileHash), 0o755), IsNil)

	w, err := o.PackfileWriter()
	c.Assert(err, IsNil)
	_, err = io.Copy(w, written.Packfile())
	c.Assert(err, IsNil)
	c.Assert(w.Close(), NotNil)

	_, err = o.EncodedObject(plumbing.AnyObject, plumbing.NewHash("a771b1e94141480861332fd0e4684d33071306c6"))
	c.Assert(err, Equals, plumbing.ErrObjectNotFound)

	iter, err := o.IterEncodedObjects(plumbing.AnyObject)
	c.Assert(err, IsNil)
	c.Assert(countObjects(c, iter), Equals, int64(f.ObjectsCount))
}

func (s *FsSuite) TestGetFromPackfileKeepDescriptors(c *C) {
	fixtures.Basic().ByTag(".git").Test(c, func(f *fixtures.Fixture) {
		fs := f.DotGit()
		dg := dotgit.NewWithOptions(fs, dotgit.Options{KeepDescriptors: true})
		o := NewObjectStorageWithOptions(dg, cache.NewObjectLRUDefault(), Options{KeepDescriptors: true})

		expected := plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")
		obj, err := o.EncodedObject(plumbing.AnyObject, expected)
		c.Assert(err, IsNil)
		c.Assert(obj.Hash(), Equals, expected)

		packfiles, err := dg.ObjectPacks()
		c.Assert(err, IsNil)

		pack1, err := dg.ObjectPack(packfiles[0])
		c.Assert(err, IsNil)

		pack1.Seek(42, io.SeekStart)

		err = o.Close()
		c.Assert(err, IsNil)

		pack2, err := dg.ObjectPack(packfiles[0])
		c.Assert(err, IsNil)

		offset, err := pack2.Seek(0, io.SeekCurrent)
		c.Assert(err, IsNil)
		c.Assert(offset, Equals, int64(0))

		err = o.Close()
		c.Assert(err, IsNil)
	})
}

func (s *FsSuite) TestGetFromPackfileMaxOpenDescriptors(c *C) {
	fs := fixtures.ByTag(".git").ByTag("multi-packfile").One().DotGit()
	o := NewObjectStorageWithOptions(dotgit.New(fs), cache.NewObjectLRUDefault(), Options{MaxOpenDescriptors: 1})

	expected := plumbing.NewHash("8d45a34641d73851e01d3754320b33bb5be3c4d3")
	obj, err := o.getFromPackfile(expected, false)
	c.Assert(err, IsNil)
	c.Assert(obj.Hash(), Equals, expected)

	expected = plumbing.NewHash("e9cfa4c9ca160546efd7e8582ec77952a27b17db")
	obj, err = o.getFromPackfile(expected, false)
	c.Assert(err, IsNil)
	c.Assert(obj.Hash(), Equals, expected)

	err = o.Close()
	c.Assert(err, IsNil)
}

func (s *FsSuite) TestGetFromPackfileMaxOpenDescriptorsLargeObjectThreshold(c *C) {
	fs := fixtures.ByTag(".git").ByTag("multi-packfile").One().DotGit()
	o := NewObjectStorageWithOptions(dotgit.New(fs), cache.NewObjectLRUDefault(), Options{
		MaxOpenDescriptors:   1,
		LargeObjectThreshold: 1,
	})

	expected := plumbing.NewHash("8d45a34641d73851e01d3754320b33bb5be3c4d3")
	obj, err := o.getFromPackfile(expected, false)
	c.Assert(err, IsNil)
	c.Assert(obj.Hash(), Equals, expected)

	expected = plumbing.NewHash("e9cfa4c9ca160546efd7e8582ec77952a27b17db")
	obj, err = o.getFromPackfile(expected, false)
	c.Assert(err, IsNil)
	c.Assert(obj.Hash(), Equals, expected)

	err = o.Close()
	c.Assert(err, IsNil)
}

func (s *FsSuite) TestGetSizeOfObjectFile(c *C) {
	fs := fixtures.ByTag(".git").ByTag("unpacked").One().DotGit()
	o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())

	// Get the size of `tree_walker.go`.
	expected := plumbing.NewHash("cbd81c47be12341eb1185b379d1c82675aeded6a")
	size, err := o.EncodedObjectSize(expected)
	c.Assert(err, IsNil)
	c.Assert(size, Equals, int64(2412))
}

func (s *FsSuite) TestGetSizeFromPackfile(c *C) {
	fixtures.Basic().ByTag(".git").Test(c, func(f *fixtures.Fixture) {
		fs := f.DotGit()
		o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())

		// Get the size of `binary.jpg`.
		expected := plumbing.NewHash("d5c0f4ab811897cadf03aec358ae60d21f91c50d")
		size, err := o.EncodedObjectSize(expected)
		c.Assert(err, IsNil)
		c.Assert(size, Equals, int64(76110))
	})
}

func (s *FsSuite) TestGetSizeOfAllObjectFiles(c *C) {
	fs := fixtures.ByTag(".git").One().DotGit()
	o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())

	// Get the size of `tree_walker.go`.
	err := o.ForEachObjectHash(func(h plumbing.Hash) error {
		size, err := o.EncodedObjectSize(h)
		c.Assert(err, IsNil)
		c.Assert(size, Not(Equals), int64(0))
		return nil
	})
	c.Assert(err, IsNil)
}

var (
	packedOnlyObject     = plumbing.NewHash("001826371662cb1114a8707d8f9a173a1d28dafc")
	looseOnlyObject      = plumbing.NewHash("03db8e1fbe133a480f2867aac478fd866686d69e")
	packedAndLooseObject = plumbing.NewHash("0097821d427a3c3385898eb13b50dcbc8702b8a3")
)

func packedAndLooseFixture() billy.Filesystem {
	return fixtures.ByTag(".git").ByTag("unpacked").ByTag("multi-packfile").One().DotGit()
}

func loosePath(h plumbing.Hash) string {
	return "objects/" + h.String()[:2] + "/" + h.String()[2:]
}

type readRecorderFS struct {
	billy.Filesystem
	reads []string
}

func (f *readRecorderFS) Open(name string) (billy.File, error) {
	f.reads = append(f.reads, "open "+filepath.ToSlash(name))
	return f.Filesystem.Open(name)
}

func (f *readRecorderFS) ReadDir(path string) ([]os.FileInfo, error) {
	f.reads = append(f.reads, "readdir "+filepath.ToSlash(path))
	return f.Filesystem.ReadDir(path)
}

func (s *FsSuite) TestGetSizeInEveryStorageState(c *C) {
	fs := packedAndLooseFixture()
	indexed := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())
	c.Assert(indexed.requireIndex(), IsNil)

	for _, t := range []struct {
		hash          plumbing.Hash
		loose, packed bool
		size          int64
		err           error
	}{
		{packedOnlyObject, false, true, 104, nil},
		{looseOnlyObject, true, false, 1683, nil},
		{packedAndLooseObject, true, true, 6019, nil},
		{plumbing.NewHash("ffffffffffffffffffffffffffffffffffffffff"), false, false, 0, plumbing.ErrObjectNotFound},
	} {
		_, err := fs.Stat(loosePath(t.hash))
		c.Assert(err == nil, Equals, t.loose)
		_, _, offset := indexed.findObjectInPackfile(t.hash)
		c.Assert(offset != -1, Equals, t.packed)

		for _, opts := range []Options{{}, {KeepDescriptors: true}, {MaxOpenDescriptors: 1}} {
			for _, loaded := range []bool{false, true} {
				dg := dotgit.NewWithOptions(fs, dotgit.Options{KeepDescriptors: opts.KeepDescriptors})
				o := NewObjectStorageWithOptions(dg, cache.NewObjectLRUDefault(), opts)
				if loaded {
					c.Assert(o.requireIndex(), IsNil)
				}

				size, err := o.EncodedObjectSize(t.hash)
				state := Commentf("%s %+v loaded=%t", t.hash, opts, loaded)
				c.Assert(err, Equals, t.err, state)
				c.Assert(size, Equals, t.size, state)
				c.Assert(o.Close(), IsNil)
			}
		}
	}
}

func (s *FsSuite) TestGetSizeWithoutObjectCache(c *C) {
	fs := packedAndLooseFixture()

	for _, loaded := range []bool{false, true} {
		for h, expected := range map[plumbing.Hash]int64{
			packedOnlyObject:     104,
			looseOnlyObject:      1683,
			packedAndLooseObject: 6019,
		} {
			o := NewObjectStorage(dotgit.New(fs), nil)
			if loaded {
				c.Assert(o.requireIndex(), IsNil)
			}

			size, err := o.EncodedObjectSize(h)
			state := Commentf("%s loaded=%t", h, loaded)
			c.Assert(err, IsNil, state)
			c.Assert(size, Equals, expected, state)
		}
	}
}

func (s *FsSuite) TestGetSizeOfObjectWrittenAfterIndexLoad(c *C) {
	o := NewObjectStorage(dotgit.New(packedAndLooseFixture()), cache.NewObjectLRUDefault())
	c.Assert(o.requireIndex(), IsNil)

	obj := &plumbing.MemoryObject{}
	obj.SetType(plumbing.BlobObject)
	_, err := obj.Write([]byte("written after the indexes"))
	c.Assert(err, IsNil)
	h, err := o.SetEncodedObject(obj)
	c.Assert(err, IsNil)

	size, err := o.EncodedObjectSize(h)
	c.Assert(err, IsNil)
	c.Assert(size, Equals, int64(25))
}

func (s *FsSuite) TestGetSizeOfPackedObjectSkipsLooseProbe(c *C) {
	fs := &readRecorderFS{Filesystem: packedAndLooseFixture()}
	o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())
	c.Assert(o.requireIndex(), IsNil)

	for h, probed := range map[plumbing.Hash]bool{
		packedOnlyObject:     false,
		packedAndLooseObject: false,
		looseOnlyObject:      true,
	} {
		fs.reads = nil
		_, err := o.EncodedObjectSize(h)
		c.Assert(err, IsNil)
		c.Assert(slices.Contains(fs.reads, "open "+loosePath(h)), Equals, probed, Commentf("%v", fs.reads))
	}
}

func (s *FsSuite) TestGetSizeOfLooseObjectLeavesIndexesUnloaded(c *C) {
	fs := &readRecorderFS{Filesystem: packedAndLooseFixture()}
	o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())

	for _, reindexed := range []bool{false, true} {
		if reindexed {
			c.Assert(o.requireIndex(), IsNil)
			o.Reindex()
		}

		fs.reads = nil
		_, err := o.EncodedObjectSize(looseOnlyObject)
		c.Assert(err, IsNil)
		c.Assert(o.index, IsNil)
		c.Assert(fs.reads, DeepEquals, []string{"open " + loosePath(looseOnlyObject)})
	}
}

func (s *FsSuite) TestGetSizePrecedenceForDamagedCopy(c *C) {
	for _, t := range []struct {
		loaded, packDamaged bool
		size                int64
		err                 string
	}{
		{true, true, 0, "EOF"},
		{true, false, 6019, "<nil>"},
		{false, true, 6019, "<nil>"},
		{false, false, 0, "zlib reading error: .*"},
	} {
		fs := packedAndLooseFixture()
		o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())
		if t.loaded {
			c.Assert(o.requireIndex(), IsNil)
		}

		damaged := []string{loosePath(packedAndLooseObject)}
		if t.packDamaged {
			var err error
			damaged, err = util.Glob(fs, "objects/pack/*.pack")
			c.Assert(err, IsNil)
			c.Assert(damaged, HasLen, 2)
		}
		for _, path := range damaged {
			c.Assert(fs.Remove(path), IsNil)
			c.Assert(util.WriteFile(fs, path, []byte("corrupt"), 0o644), IsNil)
		}

		size, err := o.EncodedObjectSize(packedAndLooseObject)
		state := Commentf("loaded=%t packDamaged=%t", t.loaded, t.packDamaged)
		c.Assert(fmt.Sprint(err), Matches, t.err, state)
		c.Assert(size, Equals, t.size, state)
	}
}

func (s *FsSuite) TestGetSizeOfObjectWhosePackWasDeleted(c *C) {
	fs := packedAndLooseFixture()
	o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())
	c.Assert(o.requireIndex(), IsNil)

	pack, _, _ := o.findObjectInPackfile(packedAndLooseObject)
	c.Assert(fs.Remove("objects/pack/pack-"+pack.String()+".pack"), IsNil)

	size, err := o.EncodedObjectSize(packedAndLooseObject)
	c.Assert(err, Equals, dotgit.ErrPackfileNotFound)
	c.Assert(size, Equals, int64(0))

	o.Reindex()
	size, err = o.EncodedObjectSize(packedAndLooseObject)
	c.Assert(err, IsNil)
	c.Assert(size, Equals, int64(6019))
}

func (s *FsSuite) TestGetSizeOfOverflowingLooseHeader(c *C) {
	var data bytes.Buffer
	w := zlib.NewWriter(&data)
	_, err := w.Write([]byte("blob 99999999999999999999999\x00"))
	c.Assert(err, IsNil)
	c.Assert(w.Close(), IsNil)

	for _, loaded := range []bool{false, true} {
		fs := packedAndLooseFixture()
		c.Assert(fs.Remove(loosePath(looseOnlyObject)), IsNil)
		c.Assert(util.WriteFile(fs, loosePath(looseOnlyObject), data.Bytes(), 0o644), IsNil)
		o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())
		if loaded {
			c.Assert(o.requireIndex(), IsNil)
		}

		size, err := o.EncodedObjectSize(looseOnlyObject)
		state := Commentf("loaded=%t", loaded)
		c.Assert(err, Equals, objfile.ErrHeader, state)
		c.Assert(size, Equals, int64(0), state)
	}
}

func (s *FsSuite) TestGetFromPackfileMultiplePackfiles(c *C) {
	fs := fixtures.ByTag(".git").ByTag("multi-packfile").One().DotGit()
	o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())

	expected := plumbing.NewHash("8d45a34641d73851e01d3754320b33bb5be3c4d3")
	obj, err := o.getFromPackfile(expected, false)
	c.Assert(err, IsNil)
	c.Assert(obj.Hash(), Equals, expected)

	expected = plumbing.NewHash("e9cfa4c9ca160546efd7e8582ec77952a27b17db")
	obj, err = o.getFromPackfile(expected, false)
	c.Assert(err, IsNil)
	c.Assert(obj.Hash(), Equals, expected)
}

func (s *FsSuite) TestGetFromPackfileMultiplePackfilesLargeObjectThreshold(c *C) {
	fs := fixtures.ByTag(".git").ByTag("multi-packfile").One().DotGit()
	o := NewObjectStorageWithOptions(dotgit.New(fs), cache.NewObjectLRUDefault(), Options{LargeObjectThreshold: 1})

	expected := plumbing.NewHash("8d45a34641d73851e01d3754320b33bb5be3c4d3")
	obj, err := o.getFromPackfile(expected, false)
	c.Assert(err, IsNil)
	c.Assert(obj.Hash(), Equals, expected)

	expected = plumbing.NewHash("e9cfa4c9ca160546efd7e8582ec77952a27b17db")
	obj, err = o.getFromPackfile(expected, false)
	c.Assert(err, IsNil)
	c.Assert(obj.Hash(), Equals, expected)
}

func (s *FsSuite) TestIter(c *C) {
	fixtures.ByTag(".git").ByTag("packfile").Test(c, func(f *fixtures.Fixture) {
		fs := f.DotGit()
		o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())

		iter, err := o.IterEncodedObjects(plumbing.AnyObject)
		c.Assert(err, IsNil)

		var count int32
		err = iter.ForEach(func(o plumbing.EncodedObject) error {
			count++
			return nil
		})

		c.Assert(err, IsNil)
		c.Assert(count, Equals, f.ObjectsCount)
	})
}

func (s *FsSuite) TestIterLargeObjectThreshold(c *C) {
	fixtures.ByTag(".git").ByTag("packfile").Test(c, func(f *fixtures.Fixture) {
		fs := f.DotGit()
		o := NewObjectStorageWithOptions(dotgit.New(fs), cache.NewObjectLRUDefault(), Options{LargeObjectThreshold: 1})

		iter, err := o.IterEncodedObjects(plumbing.AnyObject)
		c.Assert(err, IsNil)

		var count int32
		err = iter.ForEach(func(o plumbing.EncodedObject) error {
			count++
			return nil
		})

		c.Assert(err, IsNil)
		c.Assert(count, Equals, f.ObjectsCount)
	})
}

func (s *FsSuite) TestIterWithType(c *C) {
	fixtures.ByTag(".git").Test(c, func(f *fixtures.Fixture) {
		for _, t := range objectTypes {
			fs := f.DotGit()
			o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())

			iter, err := o.IterEncodedObjects(t)
			c.Assert(err, IsNil)

			err = iter.ForEach(func(o plumbing.EncodedObject) error {
				c.Assert(o.Type(), Equals, t)
				return nil
			})

			c.Assert(err, IsNil)
		}
	})
}

func (s *FsSuite) TestPackfileIter(c *C) {
	fixtures.ByTag(".git").Test(c, func(f *fixtures.Fixture) {
		fs := f.DotGit()
		dg := dotgit.New(fs)

		for _, t := range objectTypes {
			ph, err := dg.ObjectPacks()
			c.Assert(err, IsNil)

			for _, h := range ph {
				f, err := dg.ObjectPack(h)
				c.Assert(err, IsNil)

				idxf, err := dg.ObjectPackIdx(h)
				c.Assert(err, IsNil)

				iter, err := NewPackfileIter(fs, f, idxf, t, false, 0)
				c.Assert(err, IsNil)

				err = iter.ForEach(func(o plumbing.EncodedObject) error {
					c.Assert(o.Type(), Equals, t)
					return nil
				})
				c.Assert(err, IsNil)
			}
		}
	})
}

func countObjects(c *C, iter interface {
	ForEach(func(plumbing.EncodedObject) error) error
}) int64 {
	var count int64
	err := iter.ForEach(func(plumbing.EncodedObject) error {
		count++
		return nil
	})
	c.Assert(err, IsNil)
	return count
}

func copyFile(c *C, dstDir, dstFilename string, srcFile billy.File) {
	_, err := srcFile.Seek(0, 0)
	c.Assert(err, IsNil)

	err = osfs.Default.MkdirAll(dstDir, 0750|os.ModeDir)
	c.Assert(err, IsNil)

	dst, err := osfs.Default.OpenFile(filepath.Join(dstDir, dstFilename), os.O_CREATE|os.O_WRONLY, 0666)
	c.Assert(err, IsNil)
	defer dst.Close()

	_, err = io.Copy(dst, srcFile)
	c.Assert(err, IsNil)
}

// TestPackfileReindex tests that externally-added packfiles are considered by go-git
// after calling the Reindex method
func (s *FsSuite) TestPackfileReindex(c *C) {
	// obtain a standalone packfile that is not part of any other repository
	// in the fixtures:
	packFixture := fixtures.ByTag("packfile").ByTag("standalone").One()
	packFile := packFixture.Packfile()
	idxFile := packFixture.Idx()
	packFilename := packFixture.PackfileHash
	testObjectHash := plumbing.NewHash("a771b1e94141480861332fd0e4684d33071306c6") // this is an object we know exists in the standalone packfile
	fixtures.ByTag(".git").Test(c, func(f *fixtures.Fixture) {
		fs := f.DotGit()
		storer := NewStorage(fs, cache.NewObjectLRUDefault())

		// check that our test object is NOT found
		_, err := storer.EncodedObject(plumbing.CommitObject, testObjectHash)
		c.Assert(err, Equals, plumbing.ErrObjectNotFound)

		// add the external packfile+idx to the packs folder
		// this simulates a git bundle unbundle command, or a repack, for example.
		copyFile(c, filepath.Join(storer.Filesystem().Root(), "objects", "pack"),
			fmt.Sprintf("pack-%s.pack", packFilename), packFile)
		copyFile(c, filepath.Join(storer.Filesystem().Root(), "objects", "pack"),
			fmt.Sprintf("pack-%s.idx", packFilename), idxFile)

		// check that we cannot still retrieve the test object
		_, err = storer.EncodedObject(plumbing.CommitObject, testObjectHash)
		c.Assert(err, Equals, plumbing.ErrObjectNotFound)

		storer.Reindex() // actually reindex

		// Now check that the test object can be retrieved
		_, err = storer.EncodedObject(plumbing.CommitObject, testObjectHash)
		c.Assert(err, IsNil)
	})
}

func (s *FsSuite) TestPackfileIterKeepDescriptors(c *C) {
	fixtures.ByTag(".git").Test(c, func(f *fixtures.Fixture) {
		fs := f.DotGit()
		ops := dotgit.Options{KeepDescriptors: true}
		dg := dotgit.NewWithOptions(fs, ops)

		for _, t := range objectTypes {
			ph, err := dg.ObjectPacks()
			c.Assert(err, IsNil)

			for _, h := range ph {
				f, err := dg.ObjectPack(h)
				c.Assert(err, IsNil)

				idxf, err := dg.ObjectPackIdx(h)
				c.Assert(err, IsNil)

				iter, err := NewPackfileIter(fs, f, idxf, t, true, 0)
				c.Assert(err, IsNil)

				err = iter.ForEach(func(o plumbing.EncodedObject) error {
					c.Assert(o.Type(), Equals, t)
					return nil
				})
				c.Assert(err, IsNil)

				// test twice to check that packfiles are not closed
				err = iter.ForEach(func(o plumbing.EncodedObject) error {
					c.Assert(o.Type(), Equals, t)
					return nil
				})
				c.Assert(err, IsNil)
			}
		}
	})
}

func (s *FsSuite) TestGetFromObjectFileSharedCache(c *C) {
	f1 := fixtures.ByTag("worktree").One().DotGit()
	f2 := fixtures.ByTag("worktree").ByTag("submodule").One().DotGit()

	ch := cache.NewObjectLRUDefault()
	o1 := NewObjectStorage(dotgit.New(f1), ch)
	o2 := NewObjectStorage(dotgit.New(f2), ch)

	expected := plumbing.NewHash("af2d6a6954d532f8ffb47615169c8fdf9d383a1a")
	obj, err := o1.EncodedObject(plumbing.CommitObject, expected)
	c.Assert(err, IsNil)
	c.Assert(obj.Hash(), Equals, expected)

	_, err = o2.EncodedObject(plumbing.CommitObject, expected)
	c.Assert(err, Equals, plumbing.ErrObjectNotFound)
}

func (s *FsSuite) TestHashesWithPrefix(c *C) {
	// Same setup as TestGetFromObjectFile.
	fs := fixtures.ByTag(".git").ByTag("unpacked").One().DotGit()
	o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())
	expected := plumbing.NewHash("f3dfe29d268303fc6e1bbce268605fc99573406e")
	obj, err := o.EncodedObject(plumbing.AnyObject, expected)
	c.Assert(err, IsNil)
	c.Assert(obj.Hash(), Equals, expected)

	prefix, _ := hex.DecodeString("f3dfe2")
	hashes, err := o.HashesWithPrefix(prefix)
	c.Assert(err, IsNil)
	c.Assert(hashes, HasLen, 1)
	c.Assert(hashes[0].String(), Equals, "f3dfe29d268303fc6e1bbce268605fc99573406e")
}

func (s *FsSuite) TestHashesWithPrefixFromPackfile(c *C) {
	// Same setup as TestGetFromPackfile
	fixtures.Basic().ByTag(".git").Test(c, func(f *fixtures.Fixture) {
		fs := f.DotGit()
		o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())

		expected := plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")
		// Only pass the first 8 bytes
		hashes, err := o.HashesWithPrefix(expected[:8])
		c.Assert(err, IsNil)
		c.Assert(hashes, HasLen, 1)
		c.Assert(hashes[0], Equals, expected)
	})
}

func BenchmarkPackfileIter(b *testing.B) {
	defer fixtures.Clean()

	for _, f := range fixtures.ByTag(".git") {
		b.Run(f.URL, func(b *testing.B) {
			fs := f.DotGit()
			dg := dotgit.New(fs)

			for i := 0; i < b.N; i++ {
				for _, t := range objectTypes {
					ph, err := dg.ObjectPacks()
					if err != nil {
						b.Fatal(err)
					}

					for _, h := range ph {
						f, err := dg.ObjectPack(h)
						if err != nil {
							b.Fatal(err)
						}

						idxf, err := dg.ObjectPackIdx(h)
						if err != nil {
							b.Fatal(err)
						}

						iter, err := NewPackfileIter(fs, f, idxf, t, false, 0)
						if err != nil {
							b.Fatal(err)
						}

						err = iter.ForEach(func(o plumbing.EncodedObject) error {
							if o.Type() != t {
								b.Errorf("expecting %s, got %s", t, o.Type())
							}
							return nil
						})
						if err != nil {
							b.Fatal(err)
						}
					}
				}
			}
		})
	}
}

func BenchmarkPackfileIterReadContent(b *testing.B) {
	defer fixtures.Clean()

	for _, f := range fixtures.ByTag(".git") {
		b.Run(f.URL, func(b *testing.B) {
			fs := f.DotGit()
			dg := dotgit.New(fs)

			for i := 0; i < b.N; i++ {
				for _, t := range objectTypes {
					ph, err := dg.ObjectPacks()
					if err != nil {
						b.Fatal(err)
					}

					for _, h := range ph {
						f, err := dg.ObjectPack(h)
						if err != nil {
							b.Fatal(err)
						}

						idxf, err := dg.ObjectPackIdx(h)
						if err != nil {
							b.Fatal(err)
						}

						iter, err := NewPackfileIter(fs, f, idxf, t, false, 0)
						if err != nil {
							b.Fatal(err)
						}

						err = iter.ForEach(func(o plumbing.EncodedObject) error {
							if o.Type() != t {
								b.Errorf("expecting %s, got %s", t, o.Type())
							}

							r, err := o.Reader()
							if err != nil {
								b.Fatal(err)
							}

							if _, err := io.ReadAll(r); err != nil {
								b.Fatal(err)
							}

							return r.Close()
						})
						if err != nil {
							b.Fatal(err)
						}
					}
				}
			}
		})
	}
}

func BenchmarkGetObjectFromPackfile(b *testing.B) {
	defer fixtures.Clean()

	for _, f := range fixtures.Basic() {
		b.Run(f.URL, func(b *testing.B) {
			fs := f.DotGit()
			o := NewObjectStorage(dotgit.New(fs), cache.NewObjectLRUDefault())
			for i := 0; i < b.N; i++ {
				expected := plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")
				obj, err := o.EncodedObject(plumbing.AnyObject, expected)
				if err != nil {
					b.Fatal(err)
				}

				if obj.Hash() != expected {
					b.Errorf("expecting %s, got %s", expected, obj.Hash())
				}
			}
		})
	}
}

func (s *FsSuite) TestGetFromUnpackedCachesObjects(c *C) {
	fs := fixtures.ByTag(".git").ByTag("unpacked").One().DotGit()
	objectCache := cache.NewObjectLRUDefault()
	objectStorage := NewObjectStorage(dotgit.New(fs), objectCache)
	hash := plumbing.NewHash("f3dfe29d268303fc6e1bbce268605fc99573406e")

	// Assert the cache is empty initially
	_, ok := objectCache.Get(hash)
	c.Assert(ok, Equals, false)

	// Load the object
	obj, err := objectStorage.EncodedObject(plumbing.AnyObject, hash)
	c.Assert(err, IsNil)
	c.Assert(obj.Hash(), Equals, hash)

	// The object should've been cached during the load
	cachedObj, ok := objectCache.Get(hash)
	c.Assert(ok, Equals, true)
	c.Assert(cachedObj, DeepEquals, obj)

	// Assert that both objects can be read and that they both produce the same bytes

	objReader, err := obj.Reader()
	c.Assert(err, IsNil)
	objBytes, err := io.ReadAll(objReader)
	c.Assert(err, IsNil)
	c.Assert(len(objBytes), Not(Equals), 0)
	err = objReader.Close()
	c.Assert(err, IsNil)

	cachedObjReader, err := cachedObj.Reader()
	c.Assert(err, IsNil)
	cachedObjBytes, err := io.ReadAll(cachedObjReader)
	c.Assert(len(cachedObjBytes), Not(Equals), 0)
	c.Assert(err, IsNil)
	err = cachedObjReader.Close()
	c.Assert(err, IsNil)

	c.Assert(cachedObjBytes, DeepEquals, objBytes)
}

func (s *FsSuite) TestGetFromUnpackedDoesNotCacheLargeObjects(c *C) {
	fs := fixtures.ByTag(".git").ByTag("unpacked").One().DotGit()
	objectCache := cache.NewObjectLRUDefault()
	objectStorage := NewObjectStorageWithOptions(dotgit.New(fs), objectCache, Options{LargeObjectThreshold: 1})
	hash := plumbing.NewHash("f3dfe29d268303fc6e1bbce268605fc99573406e")

	// Assert the cache is empty initially
	_, ok := objectCache.Get(hash)
	c.Assert(ok, Equals, false)

	// Load the object
	obj, err := objectStorage.EncodedObject(plumbing.AnyObject, hash)
	c.Assert(err, IsNil)
	c.Assert(obj.Hash(), Equals, hash)

	// The object should not have been cached during the load
	_, ok = objectCache.Get(hash)
	c.Assert(ok, Equals, false)
}

func (s *FsSuite) TestGetFromUnpackedDoesNotCacheFailedRead(c *C) {
	hash := plumbing.NewHash("11ecaeef3be17f1bcd9846e8d1a276eda7b3ae79")
	path := "objects/11/ecaeef3be17f1bcd9846e8d1a276eda7b3ae79"

	for _, loaded := range []bool{false, true} {
		fs := fixtures.ByTag(".git").ByTag("unpacked").One().DotGit()

		f, err := fs.Open(path)
		c.Assert(err, IsNil)
		content, err := io.ReadAll(f)
		c.Assert(err, IsNil)
		c.Assert(f.Close(), IsNil)

		content[len(content)-1] ^= 0xff

		c.Assert(fs.Remove(path), IsNil)
		f, err = fs.Create(path)
		c.Assert(err, IsNil)
		_, err = f.Write(content)
		c.Assert(err, IsNil)
		c.Assert(f.Close(), IsNil)

		objectCache := cache.NewObjectLRUDefault()
		objectStorage := NewObjectStorage(dotgit.New(fs), objectCache)
		if loaded {
			c.Assert(objectStorage.requireIndex(), IsNil)
		}

		for read := 1; read <= 2; read++ {
			comment := Commentf("loaded=%t read=%d", loaded, read)

			obj, err := objectStorage.EncodedObject(plumbing.AnyObject, hash)
			c.Assert(err, ErrorMatches, "zlib: invalid checksum", comment)
			c.Assert(obj, IsNil, comment)

			_, ok := objectCache.Get(hash)
			c.Assert(ok, Equals, false, comment)
		}
	}
}

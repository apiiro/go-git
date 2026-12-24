package packfile

import (
	"bytes"
	"fmt"
	"io"
	"os"

	billy "github.com/go-git/go-billy/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/idxfile"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/utils/ioutil"
	"github.com/go-git/go-git/v5/utils/sync"
)

var (
	// ErrInvalidObject is returned by Decode when an invalid object is
	// found in the packfile.
	ErrInvalidObject = NewError("invalid git object")
	// ErrZLib is returned by Decode when there was an error unzipping
	// the packfile contents.
	ErrZLib = NewError("zlib reading error")
)

// When reading small objects from packfile it is beneficial to do so at
// once to exploit the buffered I/O. In many cases the objects are so small
// that they were already loaded to memory when the object header was
// loaded from the packfile. Wrapping in FSObject would cause this buffered
// data to be thrown away and then re-read later, with the additional
// seeking causing reloads from disk. Objects smaller than this threshold
// are now always read into memory and stored in cache instead of being
// wrapped in FSObject.
const smallObjectThreshold = 16 * 1024

// Packfile allows retrieving information from inside a packfile.
type Packfile struct {
	idxfile.Index
	fs                   billy.Filesystem
	file                 billy.File
	s                    *Scanner
	deltaBaseCache       cache.ObjectByOffset
	offsetToType         map[int64]plumbing.ObjectType
	resolving            map[plumbing.Hash]struct{}
	largeObjectThreshold int64
	packID               *plumbing.Hash
}

type offsetObject struct {
	plumbing.MemoryObject
}

// NewPackfileWithCache creates a new Packfile with the given object cache.
// If the filesystem is provided, the packfile will return FSObjects, otherwise
// it will return MemoryObjects.
func NewPackfileWithCache(
	index idxfile.Index,
	fs billy.Filesystem,
	file billy.File,
	objectCache cache.Object,
	largeObjectThreshold int64,
) *Packfile {
	s := NewScanner(file)
	return &Packfile{
		index,
		fs,
		file,
		s,
		cache.WithOffsets(objectCache),
		make(map[int64]plumbing.ObjectType),
		make(map[plumbing.Hash]struct{}),
		largeObjectThreshold,
		nil,
	}
}

// NewPackfile returns a packfile representation for the given packfile file
// and packfile idx.
// If the filesystem is provided, the packfile will return FSObjects, otherwise
// it will return MemoryObjects.
func NewPackfile(index idxfile.Index, fs billy.Filesystem, file billy.File, largeObjectThreshold int64) *Packfile {
	return NewPackfileWithCache(index, fs, file, cache.NewObjectLRUDefault(), largeObjectThreshold)
}

// Get retrieves the encoded object in the packfile with the given hash.
func (p *Packfile) Get(h plumbing.Hash) (plumbing.EncodedObject, error) {
	offset, err := p.FindOffset(h)
	if err != nil {
		return nil, err
	}

	return p.objectAtOffset(offset, h)
}

// GetByOffset retrieves the encoded object from the packfile at the given
// offset.
func (p *Packfile) GetByOffset(o int64) (plumbing.EncodedObject, error) {
	hash, err := p.FindHash(o)
	if err != nil {
		return nil, err
	}

	return p.objectAtOffset(o, hash)
}

// GetSizeByOffset retrieves the size of the encoded object from the
// packfile with the given offset.
func (p *Packfile) GetSizeByOffset(o int64) (size int64, err error) {
	if _, err := p.s.SeekFromStart(o); err != nil {
		if err == io.EOF || isInvalid(err) {
			return 0, plumbing.ErrObjectNotFound
		}

		return 0, err
	}

	h, err := p.nextObjectHeader()
	if err != nil {
		return 0, err
	}
	return p.getObjectSize(h)
}

func (p *Packfile) objectHeaderAtOffset(offset int64) (*ObjectHeader, error) {
	h, err := p.s.SeekObjectHeader(offset)
	p.s.pendingObject = nil
	return h, err
}

func (p *Packfile) nextObjectHeader() (*ObjectHeader, error) {
	h, err := p.s.NextObjectHeader()
	p.s.pendingObject = nil
	return h, err
}

func (p *Packfile) getDeltaObjectSize(delta []byte) (int64, error) {
	_, delta, err := decodeLEB128(delta) // skip src size
	if err != nil {
		return 0, err
	}
	sz, _, err := decodeLEB128(delta)
	if err != nil {
		return 0, err
	}
	return int64(sz), nil
}

func (p *Packfile) getObjectSize(h *ObjectHeader) (int64, error) {
	switch h.Type {
	case plumbing.CommitObject, plumbing.TreeObject, plumbing.BlobObject, plumbing.TagObject:
		return h.Length, nil
	case plumbing.REFDeltaObject, plumbing.OFSDeltaObject:
		buf := sync.GetBytesBuffer()
		defer sync.PutBytesBuffer(buf)

		if _, _, err := p.s.NextObject(buf); err != nil {
			return 0, err
		}

		return p.getDeltaObjectSize(buf.Bytes())
	default:
		return 0, ErrInvalidObject.AddDetails("type %q", h.Type)
	}
}

func (p *Packfile) getObjectType(h *ObjectHeader) (typ plumbing.ObjectType, err error) {
	switch h.Type {
	case plumbing.CommitObject, plumbing.TreeObject, plumbing.BlobObject, plumbing.TagObject:
		return h.Type, nil
	case plumbing.REFDeltaObject, plumbing.OFSDeltaObject:
		var offset int64
		if h.Type == plumbing.REFDeltaObject {
			if err = p.markResolving(h.Reference); err != nil {
				return
			}
			defer delete(p.resolving, h.Reference)

			offset, err = p.FindOffset(h.Reference)
			if err != nil {
				return
			}
		} else {
			offset = h.OffsetReference
		}

		if baseType, ok := p.offsetToType[offset]; ok {
			typ = baseType
		} else {
			h, err = p.objectHeaderAtOffset(offset)
			if err != nil {
				return
			}

			typ, err = p.getObjectType(h)
			if err != nil {
				return
			}
		}
	default:
		err = ErrInvalidObject.AddDetails("type %q", h.Type)
	}

	p.offsetToType[h.Offset] = typ

	return
}

func (p *Packfile) objectAtOffset(offset int64, hash plumbing.Hash) (plumbing.EncodedObject, error) {
	if obj, ok := p.cachedObject(offset, hash); ok {
		return obj, nil
	}

	h, err := p.entryHeaderAtOffset(offset)
	if err != nil {
		return nil, err
	}

	return p.getNextObject(h, hash)
}

func (p *Packfile) baseAtOffset(offset int64) (plumbing.EncodedObject, error) {
	if base, ok := p.offsetCacheGet(offset); ok {
		return base, nil
	}

	h, err := p.entryHeaderAtOffset(offset)
	if err != nil {
		return nil, err
	}

	if p.fs != nil && p.deltaBaseCache != nil && p.largeObjectThreshold > 0 && !h.Type.IsDelta() &&
		h.Length > max(smallObjectThreshold, p.largeObjectThreshold) {
		return NewFSObject(
			plumbing.ZeroHash,
			h.Type,
			h.Offset,
			h.Length,
			p.Index,
			p.fs,
			p.file.Name(),
			p.deltaBaseCache,
			p.largeObjectThreshold,
		), nil
	}

	return p.getNextMemoryObject(h, plumbing.ZeroHash)
}

func (p *Packfile) entryHeaderAtOffset(offset int64) (*ObjectHeader, error) {
	h, err := p.objectHeaderAtOffset(offset)
	if err == io.EOF || isInvalid(err) {
		return nil, plumbing.ErrObjectNotFound
	}

	return h, err
}

func (p *Packfile) cachedObject(offset int64, hash plumbing.Hash) (plumbing.EncodedObject, bool) {
	if obj, ok := p.cacheGet(hash); ok {
		p.offsetCacheGet(offset)
		return obj, true
	}

	return p.cachedByOffset(offset, hash)
}

func (p *Packfile) cachedByOffset(offset int64, hash plumbing.Hash) (plumbing.EncodedObject, bool) {
	base, ok := p.offsetCacheGet(offset)
	if !ok {
		return nil, false
	}

	obj := base.MemoryObject
	obj.SetHash(hash)

	return &obj, true
}

func (p *Packfile) getNextObject(h *ObjectHeader, hash plumbing.Hash) (plumbing.EncodedObject, error) {
	var err error

	// If we have no filesystem, we will return a MemoryObject instead
	// of an FSObject.
	if p.fs == nil {
		return p.getNextMemoryObject(h, hash)
	}

	// If the object is small enough then read it completely into memory now since
	// it is already read from disk into buffer anyway. For delta objects we want
	// to perform the optimization too, but we have to be careful about applying
	// small deltas on big objects.
	var size int64
	if h.Length <= smallObjectThreshold {
		if h.Type != plumbing.OFSDeltaObject && h.Type != plumbing.REFDeltaObject {
			return p.getNextMemoryObject(h, hash)
		}

		// For delta objects we read the delta data and apply the small object
		// optimization only if the expanded version of the object still meets
		// the small object threshold condition.
		delta, err := p.readDelta()
		if err != nil {
			return nil, err
		}

		size, err = p.getDeltaObjectSize(delta)
		if err != nil {
			return nil, err
		}
		if size <= smallObjectThreshold {
			var entry = new(offsetObject)
			var obj = &entry.MemoryObject
			obj.SetHash(hash)
			obj.SetSize(size)
			if h.Type == plumbing.REFDeltaObject {
				err = p.fillREFDeltaObjectContentWithDelta(obj, h.Reference, delta)
			} else {
				err = p.fillOFSDeltaObjectContentWithDelta(obj, h.OffsetReference, delta)
			}
			if err == nil {
				p.offsetCachePut(h.Offset, entry)
			}
			return obj, err
		}
	} else {
		size, err = p.getObjectSize(h)
		if err != nil {
			return nil, err
		}
	}

	typ, err := p.getObjectType(h)
	if err != nil {
		return nil, err
	}

	p.offsetToType[h.Offset] = typ

	return NewFSObject(
		hash,
		typ,
		h.Offset,
		size,
		p.Index,
		p.fs,
		p.file.Name(),
		p.deltaBaseCache,
		p.largeObjectThreshold,
	), nil
}

func (p *Packfile) getObjectContent(offset int64, hash plumbing.Hash) (io.ReadCloser, error) {
	h, err := p.objectHeaderAtOffset(offset)
	if err != nil {
		return nil, err
	}

	// getObjectContent is called from FSObject, so we have to explicitly
	// get memory object here to avoid recursive cycle
	obj, err := p.getNextMemoryObject(h, hash)
	if err != nil {
		return nil, err
	}

	return obj.Reader()
}

func asyncReader(p *Packfile) (io.ReadCloser, error) {
	reader := ioutil.NewReaderUsingReaderAt(p.file, p.s.r.offset)
	zr, err := sync.GetZlibReader(reader)
	if err != nil {
		return nil, fmt.Errorf("zlib reset error: %s", err)
	}

	return ioutil.NewReadCloserWithCloser(zr.Reader, func() error {
		sync.PutZlibReader(zr)
		return nil
	}), nil

}

func (p *Packfile) getReaderDirect(h *ObjectHeader) (io.ReadCloser, error) {
	switch h.Type {
	case plumbing.CommitObject, plumbing.TreeObject, plumbing.BlobObject, plumbing.TagObject:
		return asyncReader(p)
	case plumbing.REFDeltaObject:
		deltaRc, err := asyncReader(p)
		if err != nil {
			return nil, err
		}
		r, err := p.readREFDeltaObjectContent(h, deltaRc)
		if err != nil {
			return nil, err
		}
		return r, nil
	case plumbing.OFSDeltaObject:
		deltaRc, err := asyncReader(p)
		if err != nil {
			return nil, err
		}
		r, err := p.readOFSDeltaObjectContent(h, deltaRc)
		if err != nil {
			return nil, err
		}
		return r, nil
	default:
		return nil, ErrInvalidObject.AddDetails("type %q", h.Type)
	}
}

// getNextMemoryObject reads the object at h into memory. hash is the object's hash from the
// index, or ZeroHash when unknown, and then the object is cached by offset alone. Neither case
// hashes it for a key, which dominates the cost of resolving long chains of large objects.
func (p *Packfile) getNextMemoryObject(h *ObjectHeader, hash plumbing.Hash) (plumbing.EncodedObject, error) {
	var entry = new(offsetObject)
	entry.SetHash(hash)
	entry.SetType(h.Type)

	var obj plumbing.EncodedObject = entry
	if !hash.IsZero() {
		obj = &entry.MemoryObject
		obj.SetSize(h.Length)
	}

	var err error
	var mismatched bool
	switch h.Type {
	case plumbing.CommitObject, plumbing.TreeObject, plumbing.BlobObject, plumbing.TagObject:
		var inflated int64
		inflated, err = p.fillRegularObjectContent(obj)
		mismatched = inflated != h.Length
		if err == nil && mismatched && hash.IsZero() {
			err = ErrInflatedSizeMismatch
		}
	case plumbing.REFDeltaObject:
		err = p.fillREFDeltaObjectContent(obj, h.Reference)
	case plumbing.OFSDeltaObject:
		err = p.fillOFSDeltaObjectContent(obj, h.OffsetReference)
	default:
		err = ErrInvalidObject.AddDetails("type %q", h.Type)
	}

	if err != nil {
		return nil, err
	}

	p.offsetToType[h.Offset] = obj.Type()
	if !mismatched {
		p.offsetCachePut(h.Offset, entry)
	}

	return obj, nil
}

func (p *Packfile) fillRegularObjectContent(obj plumbing.EncodedObject) (n int64, err error) {
	w, err := obj.Writer()
	if err != nil {
		return 0, err
	}

	defer ioutil.CheckClose(w, &err)

	if n, _, err = p.s.NextObject(w); err != nil {
		return n, err
	}
	p.cachePut(obj)

	return n, nil
}

// readDelta reads the pending delta object's data into a new slice rather than a pooled
// buffer. Applying a delta first resolves its base, which recurses down the delta chain;
// a pooled buffer held across that recursion pins one buffer per chain level, and pooled
// buffers grow to the largest object the process has resolved.
func (p *Packfile) readDelta() ([]byte, error) {
	buf := sync.GetBytesBuffer()
	defer sync.PutBytesBuffer(buf)

	if _, _, err := p.s.NextObject(buf); err != nil {
		return nil, err
	}

	return bytes.Clone(buf.Bytes()), nil
}

func (p *Packfile) fillREFDeltaObjectContent(obj plumbing.EncodedObject, ref plumbing.Hash) error {
	delta, err := p.readDelta()
	if err != nil {
		return err
	}

	return p.fillREFDeltaObjectContentWithDelta(obj, ref, delta)
}

func (p *Packfile) readREFDeltaObjectContent(h *ObjectHeader, deltaRC io.Reader) (io.ReadCloser, error) {
	base, err := p.refBase(h.Reference)
	if err != nil {
		return nil, err
	}

	return ReaderFromDelta(base, deltaRC)
}

func (p *Packfile) fillREFDeltaObjectContentWithDelta(obj plumbing.EncodedObject, ref plumbing.Hash, delta []byte) error {
	base, err := p.refBase(ref)
	if err != nil {
		return err
	}

	obj.SetType(base.Type())
	if err = ApplyDelta(obj, base, delta); err != nil {
		return err
	}
	p.cachePut(obj)

	return nil
}

func (p *Packfile) refBase(ref plumbing.Hash) (plumbing.EncodedObject, error) {
	if base, ok := p.cacheGet(ref); ok {
		return base, nil
	}

	if err := p.markResolving(ref); err != nil {
		return nil, err
	}
	defer delete(p.resolving, ref)

	return p.Get(ref)
}

func (p *Packfile) markResolving(ref plumbing.Hash) error {
	if _, ok := p.resolving[ref]; ok {
		return ErrInvalidObject.AddDetails("reference delta cycle at %s", ref)
	}
	p.resolving[ref] = struct{}{}

	return nil
}

func (p *Packfile) fillOFSDeltaObjectContent(obj plumbing.EncodedObject, offset int64) error {
	delta, err := p.readDelta()
	if err != nil {
		return err
	}

	return p.fillOFSDeltaObjectContentWithDelta(obj, offset, delta)
}

func (p *Packfile) readOFSDeltaObjectContent(h *ObjectHeader, deltaRC io.Reader) (io.ReadCloser, error) {
	base, err := p.baseAtOffset(h.OffsetReference)
	if err != nil {
		return nil, err
	}

	return ReaderFromDelta(base, deltaRC)
}

func (p *Packfile) fillOFSDeltaObjectContentWithDelta(obj plumbing.EncodedObject, offset int64, delta []byte) error {
	base, err := p.baseAtOffset(offset)
	if err != nil {
		return err
	}

	obj.SetType(base.Type())
	if err = ApplyDelta(obj, base, delta); err != nil {
		return err
	}
	p.cachePut(obj)

	return nil
}

func (p *Packfile) cacheGet(h plumbing.Hash) (plumbing.EncodedObject, bool) {
	if p.deltaBaseCache == nil {
		return nil, false
	}

	return p.deltaBaseCache.Get(h)
}

func (p *Packfile) cachePut(obj plumbing.EncodedObject) {
	if p.deltaBaseCache == nil {
		return
	}

	if _, ok := obj.(*offsetObject); ok {
		return
	}

	p.deltaBaseCache.Put(obj)
}

func (p *Packfile) offsetCache() (cache.ObjectByOffset, plumbing.Hash, bool) {
	if p.deltaBaseCache == nil {
		return nil, plumbing.ZeroHash, false
	}

	if p.packID == nil {
		var id plumbing.Hash
		if idx, ok := p.Index.(*idxfile.MemoryIndex); ok {
			id = idx.PackfileChecksum
		}
		if id.IsZero() {
			id, _ = p.ID()
		}
		p.packID = &id
	}

	return p.deltaBaseCache, *p.packID, !p.packID.IsZero()
}

func (p *Packfile) offsetCacheGet(offset int64) (*offsetObject, bool) {
	c, pack, ok := p.offsetCache()
	if !ok {
		return nil, false
	}

	obj, _ := c.GetByOffset(pack, offset)
	entry, ok := obj.(*offsetObject)

	return entry, ok
}

func (p *Packfile) offsetCachePut(offset int64, entry *offsetObject) {
	if c, pack, ok := p.offsetCache(); ok {
		c.PutByOffset(pack, offset, entry)
	}
}

// GetAll returns an iterator with all encoded objects in the packfile.
// The iterator returned is not thread-safe, it should be used in the same
// thread as the Packfile instance.
func (p *Packfile) GetAll() (storer.EncodedObjectIter, error) {
	return p.GetByType(plumbing.AnyObject)
}

// GetByType returns all the objects of the given type.
func (p *Packfile) GetByType(typ plumbing.ObjectType) (storer.EncodedObjectIter, error) {
	switch typ {
	case plumbing.AnyObject,
		plumbing.BlobObject,
		plumbing.TreeObject,
		plumbing.CommitObject,
		plumbing.TagObject:
		entries, err := p.EntriesByOffset()
		if err != nil {
			return nil, err
		}

		return &objectIter{
			// Easiest way to provide an object decoder is just to pass a Packfile
			// instance. To not mess with the seeks, it's a new instance with a
			// different scanner but the same cache and offset to hash map for
			// reusing as much cache as possible.
			p:    p,
			iter: entries,
			typ:  typ,
		}, nil
	default:
		return nil, plumbing.ErrInvalidType
	}
}

// ID returns the ID of the packfile, which is the checksum at the end of it.
func (p *Packfile) ID() (plumbing.Hash, error) {
	prev, err := p.file.Seek(-20, io.SeekEnd)
	if err != nil {
		return plumbing.ZeroHash, err
	}

	var hash plumbing.Hash
	if _, err := io.ReadFull(p.file, hash[:]); err != nil {
		return plumbing.ZeroHash, err
	}

	if _, err := p.file.Seek(prev, io.SeekStart); err != nil {
		return plumbing.ZeroHash, err
	}

	return hash, nil
}

// Scanner returns the packfile's Scanner
func (p *Packfile) Scanner() *Scanner {
	return p.s
}

// Close the packfile and its resources.
func (p *Packfile) Close() error {
	closer, ok := p.file.(io.Closer)
	if !ok {
		return nil
	}

	return closer.Close()
}

type objectIter struct {
	p    *Packfile
	typ  plumbing.ObjectType
	iter idxfile.EntryIter
}

func (i *objectIter) Next() (plumbing.EncodedObject, error) {
	for {
		e, err := i.iter.Next()
		if err != nil {
			return nil, err
		}

		if i.typ != plumbing.AnyObject {
			if typ, ok := i.p.offsetToType[int64(e.Offset)]; ok {
				if typ != i.typ {
					continue
				}
			} else if obj, ok := i.p.cachedObject(int64(e.Offset), e.Hash); ok {
				if obj.Type() != i.typ {
					i.p.offsetToType[int64(e.Offset)] = obj.Type()
					continue
				}
				return obj, nil
			} else {
				h, err := i.p.objectHeaderAtOffset(int64(e.Offset))
				if err != nil {
					return nil, err
				}

				if h.Type == plumbing.REFDeltaObject || h.Type == plumbing.OFSDeltaObject {
					typ, err := i.p.getObjectType(h)
					if err != nil {
						return nil, err
					}
					if typ != i.typ {
						i.p.offsetToType[int64(e.Offset)] = typ
						continue
					}
					// getObjectType will seek in the file so we cannot use getNextObject safely
					return i.p.objectAtOffset(int64(e.Offset), e.Hash)
				} else {
					if h.Type != i.typ {
						i.p.offsetToType[int64(e.Offset)] = h.Type
						continue
					}
					return i.p.getNextObject(h, e.Hash)
				}
			}
		}

		obj, err := i.p.objectAtOffset(int64(e.Offset), e.Hash)
		if err != nil {
			return nil, err
		}

		return obj, nil
	}
}

func (i *objectIter) ForEach(f func(plumbing.EncodedObject) error) error {
	for {
		o, err := i.Next()
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}

		if err := f(o); err != nil {
			return err
		}
	}
}

func (i *objectIter) Close() {
	i.iter.Close()
}

// isInvalid checks whether an error is an os.PathError with an os.ErrInvalid
// error inside. It also checks for the windows error, which is different from
// os.ErrInvalid.
func isInvalid(err error) bool {
	pe, ok := err.(*os.PathError)
	if !ok {
		return false
	}

	errstr := pe.Err.Error()
	return errstr == errInvalidUnix || errstr == errInvalidWindows
}

// errInvalidWindows is the Windows equivalent to os.ErrInvalid
const errInvalidWindows = "The parameter is incorrect."

var errInvalidUnix = os.ErrInvalid.Error()

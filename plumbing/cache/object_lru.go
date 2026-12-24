package cache

import (
	"container/list"
	"sync"

	"github.com/go-git/go-git/v5/plumbing"
)

// ObjectLRU implements an object cache with an LRU eviction policy and a
// maximum size (measured in object size).
type ObjectLRU struct {
	MaxSize FileSize

	lruList
	byOffset lruList
	mut      sync.Mutex
}

type lruList struct {
	actualSize FileSize
	ll         *list.List
	cache      map[interface{}]*list.Element
}

type lruEntry struct {
	key interface{}
	obj plumbing.EncodedObject
}

type packOffset struct {
	pack   plumbing.Hash
	offset int64
}

// NewObjectLRU creates a new ObjectLRU with the given maximum size. Objects
// cached by hash and objects cached by offset are each kept within the maximum
// size.
func NewObjectLRU(maxSize FileSize) *ObjectLRU {
	return &ObjectLRU{MaxSize: maxSize}
}

// NewObjectLRUDefault creates a new ObjectLRU with the default cache size.
func NewObjectLRUDefault() *ObjectLRU {
	return &ObjectLRU{MaxSize: DefaultMaxSize}
}

// Put puts an object into the cache. If the object is already in the cache, it
// will be marked as used. Otherwise, it will be inserted. A single object might
// be evicted to make room for the new object.
func (c *ObjectLRU) Put(obj plumbing.EncodedObject) {
	c.mut.Lock()
	defer c.mut.Unlock()

	// Checked before obj.Hash(), which may compute the hash over the whole content.
	if FileSize(obj.Size()) > c.MaxSize {
		return
	}

	c.put(c.MaxSize, 1000, obj.Hash(), obj)
}

func (c *ObjectLRU) PutByOffset(pack plumbing.Hash, offset int64, obj plumbing.EncodedObject) {
	c.mut.Lock()
	defer c.mut.Unlock()

	if FileSize(obj.Size()) > c.MaxSize {
		return
	}

	c.byOffset.put(c.MaxSize, 0, packOffset{pack, offset}, obj)
}

func (l *lruList) put(maxSize FileSize, sizeHint int, key interface{}, obj plumbing.EncodedObject) {
	if l.cache == nil {
		l.actualSize = 0
		l.cache = make(map[interface{}]*list.Element, sizeHint)
		l.ll = list.New()
	}

	objSize := FileSize(obj.Size())
	if ee, ok := l.cache[key]; ok {
		oldObj := ee.Value.(lruEntry).obj
		// in this case objSize is a delta: new size - old size
		objSize -= FileSize(oldObj.Size())
		l.ll.MoveToFront(ee)
		ee.Value = lruEntry{key, obj}
	} else {
		ee := l.ll.PushFront(lruEntry{key, obj})
		l.cache[key] = ee
	}

	l.actualSize += objSize
	for l.actualSize > maxSize {
		last := l.ll.Back()
		if last == nil {
			l.actualSize = 0
			break
		}

		lastEntry := last.Value.(lruEntry)
		lastSize := FileSize(lastEntry.obj.Size())

		l.ll.Remove(last)
		delete(l.cache, lastEntry.key)
		l.actualSize -= lastSize
	}
}

// Get returns an object by its hash. It marks the object as used. If the object
// is not in the cache, (nil, false) will be returned.
func (c *ObjectLRU) Get(k plumbing.Hash) (plumbing.EncodedObject, bool) {
	c.mut.Lock()
	defer c.mut.Unlock()

	return c.get(k)
}

func (c *ObjectLRU) GetByOffset(pack plumbing.Hash, offset int64) (plumbing.EncodedObject, bool) {
	c.mut.Lock()
	defer c.mut.Unlock()

	return c.byOffset.get(packOffset{pack, offset})
}

func (l *lruList) get(key interface{}) (plumbing.EncodedObject, bool) {
	ee, ok := l.cache[key]
	if !ok {
		return nil, false
	}

	l.ll.MoveToFront(ee)
	return ee.Value.(lruEntry).obj, true
}

// Clear the content of this object cache.
func (c *ObjectLRU) Clear() {
	c.mut.Lock()
	defer c.mut.Unlock()

	c.lruList = lruList{}
	c.byOffset = lruList{}
}

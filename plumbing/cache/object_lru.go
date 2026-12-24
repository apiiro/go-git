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

	actualSize FileSize
	ll         *list.List
	cache      map[interface{}]*list.Element
	mut        sync.Mutex
}

type lruEntry struct {
	key interface{}
	obj plumbing.EncodedObject
}

type packOffset struct {
	pack   plumbing.Hash
	offset int64
}

// NewObjectLRU creates a new ObjectLRU with the given maximum size. The maximum
// size will never be exceeded.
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

	c.put(obj.Hash(), obj)
}

func (c *ObjectLRU) PutByOffset(pack plumbing.Hash, offset int64, obj plumbing.EncodedObject) {
	c.mut.Lock()
	defer c.mut.Unlock()

	if FileSize(obj.Size()) > c.MaxSize {
		return
	}

	c.put(packOffset{pack, offset}, obj)
}

func (c *ObjectLRU) put(key interface{}, obj plumbing.EncodedObject) {
	if c.cache == nil {
		c.actualSize = 0
		c.cache = make(map[interface{}]*list.Element, 1000)
		c.ll = list.New()
	}

	objSize := FileSize(obj.Size())
	if ee, ok := c.cache[key]; ok {
		oldObj := ee.Value.(lruEntry).obj
		// in this case objSize is a delta: new size - old size
		objSize -= FileSize(oldObj.Size())
		c.ll.MoveToFront(ee)
		ee.Value = lruEntry{key, obj}
	} else {
		ee := c.ll.PushFront(lruEntry{key, obj})
		c.cache[key] = ee
	}

	c.actualSize += objSize
	for c.actualSize > c.MaxSize {
		last := c.ll.Back()
		if last == nil {
			c.actualSize = 0
			break
		}

		lastEntry := last.Value.(lruEntry)
		lastSize := FileSize(lastEntry.obj.Size())

		c.ll.Remove(last)
		delete(c.cache, lastEntry.key)
		c.actualSize -= lastSize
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

	return c.get(packOffset{pack, offset})
}

func (c *ObjectLRU) get(key interface{}) (plumbing.EncodedObject, bool) {
	ee, ok := c.cache[key]
	if !ok {
		return nil, false
	}

	c.ll.MoveToFront(ee)
	return ee.Value.(lruEntry).obj, true
}

// Clear the content of this object cache.
func (c *ObjectLRU) Clear() {
	c.mut.Lock()
	defer c.mut.Unlock()

	c.ll = nil
	c.cache = nil
	c.actualSize = 0
}

package packfile_test

import (
	"bytes"
	"io"
	"testing"

	fixtures "github.com/go-git/go-git-fixtures/v4"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/idxfile"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
)

func BenchmarkFirstReadByHash(b *testing.B) {
	f, idxBytes, hashes, delta := largestFixturePack(b)

	for _, bench := range []struct {
		name string
		hash plumbing.Hash
	}{
		{"firstInIndex", hashes[0]},
		{"firstOFSDeltaInIndex", delta},
	} {
		b.Run(bench.name, func(b *testing.B) {
			pack := f.Packfile()
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				p := packfile.NewPackfileWithCache(
					decodeBenchIndex(b, idxBytes), nil, pack, cache.NewObjectLRUDefault(), 0)
				b.StartTimer()

				if _, err := p.Get(bench.hash); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkReadAllByHash(b *testing.B) {
	f, idxBytes, hashes, _ := largestFixturePack(b)
	pack := f.Packfile()

	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		p := packfile.NewPackfileWithCache(
			decodeBenchIndex(b, idxBytes), nil, pack, cache.NewObjectLRUDefault(), 0)
		b.StartTimer()

		for _, h := range hashes {
			if _, err := p.Get(h); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func decodeBenchIndex(b *testing.B, data []byte) *idxfile.MemoryIndex {
	idx := idxfile.NewMemoryIndex()
	if err := idxfile.NewDecoder(bytes.NewReader(data)).Decode(idx); err != nil {
		b.Fatal(err)
	}

	return idx
}

func largestFixturePack(b *testing.B) (*fixtures.Fixture, []byte, []plumbing.Hash, plumbing.Hash) {
	var f *fixtures.Fixture
	for _, candidate := range fixtures.ByTag("packfile") {
		if f == nil || candidate.ObjectsCount > f.ObjectsCount {
			f = candidate
		}
	}

	data, err := io.ReadAll(f.Idx())
	if err != nil {
		b.Fatal(err)
	}

	idx := decodeBenchIndex(b, data)
	entries, err := idx.Entries()
	if err != nil {
		b.Fatal(err)
	}

	scanner := packfile.NewScanner(f.Packfile())
	var hashes []plumbing.Hash
	var delta plumbing.Hash
	for {
		entry, err := entries.Next()
		if err == io.EOF {
			return f, data, hashes, delta
		}
		if err != nil {
			b.Fatal(err)
		}

		hashes = append(hashes, entry.Hash)
		h, err := scanner.SeekObjectHeader(int64(entry.Offset))
		if err != nil {
			b.Fatal(err)
		}
		if delta.IsZero() && h.Type == plumbing.OFSDeltaObject {
			delta = entry.Hash
		}
	}
}

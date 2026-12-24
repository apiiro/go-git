package filesystem

import (
	"fmt"
	"io"
	"testing"

	fixtures "github.com/go-git/go-git-fixtures/v4"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/idxfile"
)

type reverseLookupSpy struct {
	idxfile.Index
	t *testing.T
}

func (i reverseLookupSpy) FindHash(int64) (plumbing.Hash, error) {
	i.t.Error("reverse lookup ran")
	return plumbing.ZeroHash, plumbing.ErrObjectNotFound
}

func TestReadsByHashNeverRunReverseLookup(t *testing.T) {
	largest := fixtures.ByURL("https://github.com/src-d/go-git.git").ByTag("packfile").One()

	for name, fixture := range map[string]*fixtures.Fixture{
		"ofs delta": fixtures.Basic().ByTag("ofs-delta").One(),
		"ref delta": fixtures.Basic().ByTag("ref-delta").One(),
		"largest":   largest,
	} {
		for _, threshold := range []int64{0, 1} {
			for _, keep := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/threshold %d/keep %t", name, threshold, keep), func(t *testing.T) {
					storage := NewStorageWithOptions(fixture.DotGit(), cache.NewObjectLRUDefault(),
						Options{KeepDescriptors: keep, LargeObjectThreshold: threshold})
					defer func() { require.NoError(t, storage.Close()) }()
					require.NoError(t, storage.requireIndex())

					var hashes []plumbing.Hash
					for pack, index := range storage.index {
						entries, err := index.Entries()
						require.NoError(t, err)
						for {
							entry, err := entries.Next()
							if err == io.EOF {
								break
							}
							require.NoError(t, err)
							hashes = append(hashes, entry.Hash)
						}
						storage.index[pack] = reverseLookupSpy{index, t}
					}
					require.NotEmpty(t, hashes)

					for _, h := range hashes {
						size, err := storage.EncodedObjectSize(h)
						require.NoError(t, err)
						obj, err := storage.EncodedObject(plumbing.AnyObject, h)
						require.NoError(t, err)
						reader, err := obj.Reader()
						require.NoError(t, err)
						content, err := io.ReadAll(reader)
						require.NoError(t, err)
						require.NoError(t, reader.Close())
						if threshold == 0 {
							require.Equal(t, h, plumbing.ComputeHash(obj.Type(), content))
						}
						require.Equal(t, int64(len(content)), size)
					}
				})
			}
		}
	}
}

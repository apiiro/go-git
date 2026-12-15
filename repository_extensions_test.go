package git

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	formatcfg "github.com/go-git/go-git/v5/plumbing/format/config"
	"github.com/go-git/go-git/v5/storage/memory"
)

func TestVerifyExtensions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		setup   func(*testing.T, *config.Config)
		wantErr string
	}{
		{
			name: "repositoryformatversion=0: invalid extension",
			setup: func(t *testing.T, cfg *config.Config) {
				cfg.Core.RepositoryFormatVersion = formatcfg.Version_0
				cfg.Raw.Section("extensions").SetOption("unknown", "foo")
				cfg.Raw.Section("extensions").SetOption("objectformat", "sha1")
			},
			wantErr: "repositoryformatversion does not support extension: unknown, objectformat",
		},
		{
			name: "repositoryformatversion=0: allows supported noop",
			setup: func(t *testing.T, cfg *config.Config) {
				cfg.Core.RepositoryFormatVersion = formatcfg.Version_0
				cfg.Raw.Section("extensions").SetOption("noop", "bar")
			},
		},
		{
			name: "repositoryformatversion='': allows supported noop",
			setup: func(t *testing.T, cfg *config.Config) {
				cfg.Raw.Section("extensions").SetOption("noop", "bar")
			},
		},
		{
			name: "repositoryformatversion=1: rejects unknown extensions",
			setup: func(t *testing.T, cfg *config.Config) {
				cfg.Core.RepositoryFormatVersion = formatcfg.Version_1
				cfg.Raw.Section("extensions").SetOption("unknownext", "true")
			},
			wantErr: "unknown extension: unknownext",
		},
		{
			name: "repositoryformatversion=1: allows known extension",
			setup: func(t *testing.T, cfg *config.Config) {
				cfg.Core.RepositoryFormatVersion = formatcfg.Version_1
				cfg.Raw.Section("extensions").SetOption("NOOP", "foo")
				cfg.Raw.Section("extensions").SetOption("noop-v1", "bar")
			},
		},
		{
			name: "repositoryformatversion=0: allows partialClone",
			setup: func(t *testing.T, cfg *config.Config) {
				cfg.Core.RepositoryFormatVersion = formatcfg.Version_0
				cfg.Raw.Section("extensions").SetOption("partialClone", "origin")
			},
		},
		{
			name: "repositoryformatversion=1: allows partialClone",
			setup: func(t *testing.T, cfg *config.Config) {
				cfg.Core.RepositoryFormatVersion = formatcfg.Version_1
				cfg.Raw.Section("extensions").SetOption("partialClone", "origin")
			},
		},
		{
			name: "repositoryformatversion=1: rejects objectformat=sha1", // not supported in go-git/v5
			setup: func(t *testing.T, cfg *config.Config) {
				cfg.Core.RepositoryFormatVersion = formatcfg.Version_1
				cfg.Raw.Section("extensions").SetOption("objectformat", "sha1")
			},
			wantErr: "unknown extension: objectformat",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			st := memory.NewStorage()

			r, err := Init(st, nil)
			require.NoError(t, err)
			require.NotNil(t, r)

			cfg, err := st.Config()
			require.NoError(t, err)

			tt.setup(t, cfg)
			require.NoError(t, st.SetConfig(cfg))

			r, err = Open(st, nil)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, r)
			} else {
				require.NoError(t, err)
				assert.NotNil(t, r)
			}
		})
	}
}

func TestPlainOpenRepositoryExtensions(t *testing.T) {
	for _, version := range []string{"0", "1"} {
		for _, key := range []string{"worktreeConfig", "preciousObjects"} {
			t.Run(version+"/"+key, func(t *testing.T) {
				dir := t.TempDir()
				r, err := PlainInit(dir, false)
				require.NoError(t, err)
				obj := r.Storer.NewEncodedObject()
				obj.SetType(plumbing.BlobObject)
				w, err := obj.Writer()
				require.NoError(t, err)
				_, err = w.Write([]byte("precious"))
				require.NoError(t, err)
				require.NoError(t, w.Close())
				hash, err := r.Storer.SetEncodedObject(obj)
				require.NoError(t, err)

				path := filepath.Join(dir, ".git", "config")
				data := "[core]\nrepositoryformatversion = " + version + "\n[extensions]\n" + key + " = true\n"
				if version == "1" {
					data += key + " = false\n" + key + " = 2\n"
				}
				require.NoError(t, os.WriteFile(path, []byte(data), 0600))
				r, err = PlainOpen(dir)
				require.NoError(t, err)
				cfg, err := r.Config()
				require.NoError(t, err)
				require.NoError(t, r.SetConfig(cfg))
				r, err = PlainOpen(dir)
				require.NoError(t, err)

				_, err = r.Worktree()
				if key == "worktreeConfig" {
					require.ErrorIs(t, err, ErrWorktreeConfig)
				} else {
					require.NoError(t, err)
					require.ErrorIs(t, r.DeleteObject(hash), ErrPreciousObjects)
					require.ErrorIs(t, r.Prune(PruneOptions{Handler: r.DeleteObject}), ErrPreciousObjects)
					require.ErrorIs(t, r.RepackObjects(&RepackConfig{}), ErrPreciousObjects)
				}
				_, err = r.BlobObject(hash)
				require.NoError(t, err)
			})
		}
	}
}

func TestPlainOpenExtensionValidation(t *testing.T) {
	for _, tt := range []struct {
		name, version, options string
		want                   error
	}{
		{"unknown", "1", "worktreeConfig = true\npreciousObjects = true\nunknown = true", ErrUnknownExtension},
		{"objectFormat", "0", "preciousObjects = true\nobjectFormat = sha1", ErrUnsupportedExtensionRepositoryFormatVersion},
		{"future format", "2", "worktreeConfig = true", ErrUnsupportedRepositoryFormatVersion},
		{"invalid boolean", "1", "preciousObjects = maybe", ErrUnknownExtension},
		{"disabled", "1", "worktreeConfig = OFF\npreciousObjects = false", nil},
		{"overridden", "1", "worktreeConfig = true\nworktreeConfig = 00\npreciousObjects = yes\npreciousObjects = no", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			_, err := PlainInit(dir, false)
			require.NoError(t, err)
			data := "[core]\nrepositoryformatversion = " + tt.version + "\n[extensions]\n" + tt.options + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "config"), []byte(data), 0600))
			r, err := PlainOpen(dir)
			require.ErrorIs(t, err, tt.want)
			if tt.want == nil {
				_, err = r.Worktree()
				require.NoError(t, err)
				require.NoError(t, r.Prune(PruneOptions{Handler: r.DeleteObject}))
			}
		})
	}
}

func TestImplicitExtensionBooleans(t *testing.T) {
	dir := t.TempDir()
	_, err := PlainInit(dir, false)
	require.NoError(t, err)
	path := filepath.Join(dir, ".git", "config")
	require.NoError(t, os.WriteFile(path, []byte("[extensions]\nworktreeConfig\npreciousObjects\n"), 0600))
	r, err := PlainOpen(dir)
	require.NoError(t, err)
	_, err = r.Worktree()
	require.ErrorIs(t, err, ErrWorktreeConfig)
	require.ErrorIs(t, r.DeleteObject(plumbing.ZeroHash), ErrPreciousObjects)
	cfg, err := r.Config()
	require.NoError(t, err)
	require.NoError(t, r.SetConfig(cfg))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(data), "preciousObjects = true")
	require.Contains(t, string(data), "worktreeConfig = true")
}

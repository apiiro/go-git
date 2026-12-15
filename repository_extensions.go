package git

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v5/config"
	cfgformat "github.com/go-git/go-git/v5/plumbing/format/config"
)

var (
	// ErrUnsupportedExtensionRepositoryFormatVersion represents when an
	// extension being used is not compatible with the repository's
	// core.repositoryFormatVersion.
	ErrUnsupportedExtensionRepositoryFormatVersion = errors.New("core.repositoryformatversion does not support extension")

	// ErrUnsupportedRepositoryFormatVersion represents when an repository
	// is using a format version that is not supported.
	ErrUnsupportedRepositoryFormatVersion = errors.New("core.repositoryformatversion not supported")

	// ErrUnknownExtension represents when a repository has an extension
	// which is unknown or unsupported by go-git.
	ErrUnknownExtension = errors.New("unknown extension")

	// ErrPreciousObjects prevents maintenance from discarding objects.
	ErrPreciousObjects = errors.New("object removal disabled by extensions.preciousObjects")

	// ErrWorktreeConfig prevents using a worktree without its local settings.
	ErrWorktreeConfig = errors.New("per-worktree configuration is not supported")

	// builtinExtensions defines the Git extensions that are supported by
	// the core go-git implementation.
	//
	// Some extensions are storage-specific, those are defined by the Storers
	// themselves by implementing the ExtensionChecker interface.
	builtinExtensions = map[string]struct{}{
		// noop does not change git’s behavior at all.
		// It is useful only for testing format-1 compatibility.
		//
		// This extension is respected regardless of the
		// core.repositoryFormatVersion setting.
		"noop": {},

		// noop-v1 does not change git’s behavior at all.
		// It is useful only for testing format-1 compatibility.
		"noop-v1": {},

		// partialclone marks a clone made with --filter, whose filtered-out
		// objects are absent until a promisor remote fetches them. go-git
		// does not fetch them; reading one returns plumbing.ErrObjectNotFound,
		// which callers tolerating missing blobs already handle.
		"partialclone": {},

		// Neither affects object reads. Open records the restrictions on
		// worktree access and object removal for the repository handle.
		"worktreeconfig":  {},
		"preciousobjects": {},
	}

	// Some Git extensions were supported upstream before the introduction
	// of repositoryformatversion. These are the only extensions that can be
	// enabled while core.repositoryformatversion is unset or set to 0.
	// Keys are lower case: extensions() lower-cases the names it reads.
	extensionsValidForV0 = map[string]struct{}{
		"noop":            {},
		"partialclone":    {},
		"preciousobjects": {},
		"worktreeconfig":  {},
	}
)

type extension struct {
	name  string
	value string
}

func extensions(cfg *config.Config) []extension {
	if cfg == nil || cfg.Raw == nil {
		return nil
	}

	if !cfg.Raw.HasSection("extensions") {
		return nil
	}

	section := cfg.Raw.Section("extensions")
	out := make([]extension, 0, len(section.Options))
	for _, opt := range section.Options {
		out = append(out, extension{name: strings.ToLower(opt.Key), value: strings.ToLower(opt.Value)})
	}

	return out
}

func (r *Repository) verifyExtensions(cfg *config.Config) error {
	needed := extensions(cfg)

	switch cfg.Core.RepositoryFormatVersion {
	case "", cfgformat.Version_0, cfgformat.Version_1:
	default:
		return fmt.Errorf("%w: %q",
			ErrUnsupportedRepositoryFormatVersion,
			cfg.Core.RepositoryFormatVersion)
	}

	if len(needed) > 0 {
		if cfg.Core.RepositoryFormatVersion == cfgformat.Version_0 ||
			cfg.Core.RepositoryFormatVersion == "" {
			var unsupported []string
			for _, ext := range needed {
				if _, ok := extensionsValidForV0[ext.name]; !ok {
					unsupported = append(unsupported, ext.name)
				}
			}
			if len(unsupported) > 0 {
				return fmt.Errorf("%w: %s",
					ErrUnsupportedExtensionRepositoryFormatVersion,
					strings.Join(unsupported, ", "))
			}
		}

		var missing []string
		for _, ext := range needed {
			if _, ok := builtinExtensions[ext.name]; !ok {
				missing = append(missing, ext.name)
				continue
			}
			if ext.name != "worktreeconfig" && ext.name != "preciousobjects" {
				continue
			}
			enabled, err := ext.boolean()
			if err != nil {
				return err
			}
			// As with Options.Get, the last occurrence wins.
			if ext.name == "worktreeconfig" {
				r.worktreeConfig = enabled
			} else {
				r.preciousObjects = enabled
			}
		}

		if len(missing) > 0 {
			return fmt.Errorf("%w: %s", ErrUnknownExtension, strings.Join(missing, ", "))
		}
	}

	return nil
}

func (ext extension) boolean() (bool, error) {
	switch ext.value {
	case "", "off", "false", "no":
		return false, nil
	case "on", "true", "yes":
		return true, nil
	}
	n, err := strconv.Atoi(ext.value)
	if err != nil {
		return false, fmt.Errorf("%w: invalid boolean for %s", ErrUnknownExtension, ext.name)
	}
	return n != 0, nil
}

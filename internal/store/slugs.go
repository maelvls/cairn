package store

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
)

// Slugs give an artifact a short address, /{slug}. An artifact has at most
// one current slug (artifacts.slug), but every slug it ever had stays in
// artifact_slugs and keeps resolving to it, so links shared before a rename
// keep working. A slug is therefore never handed to another artifact while
// its first owner exists.

var slugRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`)

// uuidShape matches artifact and version ids: a slug must never look like
// one, so /artifacts/{ref} stays unambiguous.
var uuidShape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// reservedSlugs are the first path segments of Cairn's own routes, plus the
// version alias: a slug spelled like one would be unreachable or confusing.
var reservedSlugs = map[string]bool{
	"api": true, "artifacts": true, "shared": true, "login": true, "logout": true,
	"admin": true, "auth": true, "oauth": true, "mcp": true, "healthz": true,
	"latest": true, "static": true, "assets": true, "favicon-ico": true,
}

// ErrSlugTaken is returned when a slug belongs (now or in the past) to
// another artifact.
var ErrSlugTaken = errors.New("slug is already used by another artifact")

// ErrInvalidSlug is returned for a slug outside the allowed shape.
type ErrInvalidSlug struct{ Slug, Reason string }

func (e ErrInvalidSlug) Error() string {
	return fmt.Sprintf("invalid slug %q: %s", e.Slug, e.Reason)
}

// ValidateSlug checks a slug: 1–64 lowercase letters, digits and inner
// dashes, not a reserved word, not shaped like an id.
func ValidateSlug(slug string) error {
	switch {
	case !slugRe.MatchString(slug):
		return ErrInvalidSlug{slug, "use 1-64 lowercase letters, digits and dashes, starting and ending with a letter or digit"}
	case reservedSlugs[slug]:
		return ErrInvalidSlug{slug, "reserved by Cairn"}
	case uuidShape.MatchString(slug):
		return ErrInvalidSlug{slug, "must not look like an id"}
	}
	return nil
}

// SetArtifactSlug makes slug the artifact's current slug. Its earlier slugs
// stay reserved to it and keep resolving. An empty slug clears the current
// one (earlier links still work). Returns ErrSlugTaken when another artifact
// holds or held the slug.
func (s *Store) SetArtifactSlug(artifactID, slug string) error {
	if slug != "" {
		if err := ValidateSlug(slug); err != nil {
			return err
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := setSlugTx(tx, artifactID, slug); err != nil {
		return err
	}
	return tx.Commit()
}

// setSlugTx is SetArtifactSlug inside tx, the slug already validated.
func setSlugTx(tx *sql.Tx, artifactID, slug string) error {
	// Write first: the transaction takes SQLite's write lock up front, so a
	// concurrent claim of the same slug waits instead of failing on a stale
	// read, and an unknown artifact is ErrNotFound rather than a foreign-key
	// error.
	res, err := tx.Exec(`UPDATE artifacts SET slug = ?, updated_at = ? WHERE id = ?`, slug, now(), artifactID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if slug != "" {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO artifact_slugs (slug, artifact_id, created_at) VALUES (?, ?, ?)`, slug, artifactID, now()); err != nil {
			return err
		}
		var owner string
		if err := tx.QueryRow(`SELECT artifact_id FROM artifact_slugs WHERE slug = ?`, slug).Scan(&owner); err != nil {
			return err
		}
		if owner != artifactID {
			return ErrSlugTaken
		}
	}
	return nil
}

// ArtifactBySlug returns the artifact a slug names: its current slug or one
// it had before.
func (s *Store) ArtifactBySlug(slug string) (*Artifact, error) {
	return scanArtifact(s.db.QueryRow(`SELECT a.id, a.name, a.description, a.public, a.created_at, a.updated_at, a.created_by, a.slug
		FROM artifacts a JOIN artifact_slugs sl ON sl.artifact_id = a.id
		WHERE sl.slug = ?`, slug))
}

// ArtifactSlugs lists every slug of an artifact, oldest first.
func (s *Store) ArtifactSlugs(artifactID string) ([]string, error) {
	rows, err := s.db.Query(`SELECT slug FROM artifact_slugs WHERE artifact_id = ? ORDER BY created_at, rowid`, artifactID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sl string
		if err := rows.Scan(&sl); err != nil {
			return nil, err
		}
		out = append(out, sl)
	}
	return out, rows.Err()
}

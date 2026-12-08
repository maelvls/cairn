-- Custom slugs: short addresses such as /plan-garage for an artifact.
-- artifacts.slug is the current one ('' when none). artifact_slugs keeps every
-- slug an artifact ever had, the current one included, so a link shared with
-- an old slug keeps working after a rename: a slug belongs to its artifact
-- until the artifact is deleted.
ALTER TABLE artifacts ADD COLUMN slug TEXT NOT NULL DEFAULT '';

CREATE TABLE artifact_slugs (
    slug        TEXT PRIMARY KEY,
    artifact_id TEXT NOT NULL REFERENCES artifacts(id) ON DELETE CASCADE,
    created_at  TEXT NOT NULL
);

CREATE INDEX artifact_slugs_artifact ON artifact_slugs(artifact_id);

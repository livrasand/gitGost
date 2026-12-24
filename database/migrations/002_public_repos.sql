-- Migration 002: public anonymous repositories.
--
-- Run this file alone in the Supabase SQL editor. It does not touch the policies
-- of existing tables, so it is safe to run more than once.
--
-- Both tables have RLS enabled and no policies: only the server's service key
-- can read or write them.

BEGIN;

CREATE TABLE IF NOT EXISTS anonymous_repos (
    id TEXT PRIMARY KEY,
    owner_token_hash TEXT NOT NULL,
    forge TEXT NOT NULL CHECK (forge IN ('github', 'codeberg')),
    forge_owner TEXT NOT NULL,
    forge_repo TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    license TEXT NOT NULL,
    visibility TEXT NOT NULL DEFAULT 'public' CHECK (visibility = 'public'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at TIMESTAMPTZ,
    UNIQUE (forge, forge_owner, forge_repo)
);

CREATE INDEX IF NOT EXISTS idx_anonymous_repos_owner
    ON anonymous_repos(owner_token_hash) WHERE deleted_at IS NULL;

ALTER TABLE anonymous_repos ENABLE ROW LEVEL SECURITY;

CREATE TABLE IF NOT EXISTS anonymous_repo_commits (
    repo_id TEXT NOT NULL REFERENCES anonymous_repos(id) ON DELETE CASCADE,
    original_sha TEXT NOT NULL,
    anonymized_sha TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (repo_id, original_sha)
);

ALTER TABLE anonymous_repo_commits ENABLE ROW LEVEL SECURITY;

COMMIT;

-- Check: both should return one row each.
SELECT table_name FROM information_schema.tables
WHERE table_schema = 'public' AND table_name IN ('anonymous_repos', 'anonymous_repo_commits');

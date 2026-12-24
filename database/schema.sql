-- gitGost Database Schema for Supabase
-- Database location: Central Europe (Zurich)
-- Privacy: Only stores counter + repo name + PR URL. Zero personal data.

-- Create table for anonymous PR records
CREATE TABLE IF NOT EXISTS prs (
    id BIGSERIAL PRIMARY KEY,
    owner TEXT NOT NULL,
    repo TEXT NOT NULL,
    url TEXT NOT NULL UNIQUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Create index for faster queries on created_at (for recent PRs)
CREATE INDEX IF NOT EXISTS idx_prs_created_at ON prs(created_at DESC);

-- Create unique index on url to prevent duplicate PR records
-- Using CONCURRENTLY for live DB to avoid locking (requires separate transaction)
-- Note: For initial setup, the UNIQUE constraint above is sufficient
-- For migration on existing DB, run: CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS idx_prs_url_unique ON prs(url);

-- Enable Row Level Security (RLS)
ALTER TABLE prs ENABLE ROW LEVEL SECURITY;

-- Policy: Allow anonymous inserts (for recording PRs)
CREATE POLICY "Allow anonymous inserts" ON prs
    FOR INSERT
    WITH CHECK (true);

-- Policy: Allow public read access (for stats and recent PRs)
CREATE POLICY "Allow public read access" ON prs
    FOR SELECT
    USING (true);

-- No UPDATE or DELETE policies - data is immutable once created

-- Karma table by hash
CREATE TABLE IF NOT EXISTS karma (
    hash TEXT PRIMARY KEY,
    karma INTEGER NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

ALTER TABLE karma ENABLE ROW LEVEL SECURITY;
CREATE POLICY "Allow anonymous upsert karma" ON karma
    FOR INSERT
    WITH CHECK (true);
CREATE POLICY "Allow anonymous update karma" ON karma
    FOR UPDATE
    USING (true)
    WITH CHECK (true);
CREATE POLICY "Allow public read karma" ON karma
    FOR SELECT
    USING (true);

-- Reports table by hash
CREATE TABLE IF NOT EXISTS reports (
    id BIGSERIAL PRIMARY KEY,
    hash TEXT NOT NULL,
    reason TEXT NOT NULL,
    ip_hash TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

ALTER TABLE reports ADD COLUMN IF NOT EXISTS ip_hash TEXT;
CREATE INDEX IF NOT EXISTS idx_reports_hash ON reports(hash);
CREATE UNIQUE INDEX IF NOT EXISTS idx_reports_hash_ip_hash ON reports(hash, ip_hash);
ALTER TABLE reports DROP COLUMN IF EXISTS ip;
DROP INDEX IF EXISTS idx_reports_hash_ip;
ALTER TABLE reports ENABLE ROW LEVEL SECURITY;
CREATE POLICY "Allow anonymous insert reports" ON reports
    FOR INSERT
    WITH CHECK (true);
CREATE POLICY "Allow public read reports" ON reports
    FOR SELECT
    USING (true);

-- Anonymous comments table
CREATE TABLE IF NOT EXISTS comments (
    id BIGSERIAL PRIMARY KEY,
    owner TEXT NOT NULL,
    repo TEXT NOT NULL,
    url TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_comments_created_at ON comments(created_at DESC);
ALTER TABLE comments ENABLE ROW LEVEL SECURITY;
CREATE POLICY "Allow anonymous insert comments" ON comments
    FOR INSERT
    WITH CHECK (true);
CREATE POLICY "Allow public read comments" ON comments
    FOR SELECT
    USING (true);

-- Anonymous thread authors table (hash only, to mark OP)
CREATE TABLE IF NOT EXISTS thread_authors (
    kind TEXT NOT NULL,
    owner TEXT NOT NULL,
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    hash TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (kind, owner, repo, number)
);

ALTER TABLE thread_authors ENABLE ROW LEVEL SECURITY;
CREATE POLICY "Allow anonymous upsert thread_authors" ON thread_authors
    FOR INSERT
    WITH CHECK (true);
CREATE POLICY "Allow anonymous update thread_authors" ON thread_authors
    FOR UPDATE
    USING (true)
    WITH CHECK (true);
CREATE POLICY "Allow public read thread_authors" ON thread_authors
    FOR SELECT
    USING (true);

CREATE TABLE IF NOT EXISTS anonymous_identities (
    token_hash TEXT PRIMARY KEY,
    status TEXT NOT NULL DEFAULT 'active',
    reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    blocked_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_anonymous_identities_status ON anonymous_identities(status);

ALTER TABLE anonymous_identities ENABLE ROW LEVEL SECURITY;
CREATE POLICY "Allow anonymous insert anonymous_identities" ON anonymous_identities
    FOR INSERT
    WITH CHECK (true);
CREATE POLICY "Allow anonymous update anonymous_identities" ON anonymous_identities
    FOR UPDATE
    USING (true)
    WITH CHECK (true);
CREATE POLICY "Allow public read anonymous_identities" ON anonymous_identities
    FOR SELECT
    USING (true);

CREATE TABLE IF NOT EXISTS identity_repo_hashes (
    public_hash TEXT PRIMARY KEY,
    token_hash TEXT NOT NULL,
    owner TEXT NOT NULL,
    repo TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (token_hash, owner, repo)
);

CREATE INDEX IF NOT EXISTS idx_identity_repo_hashes_token_hash ON identity_repo_hashes(token_hash);
CREATE INDEX IF NOT EXISTS idx_identity_repo_hashes_repo ON identity_repo_hashes(owner, repo);

ALTER TABLE identity_repo_hashes ENABLE ROW LEVEL SECURITY;
CREATE POLICY "Allow anonymous insert identity_repo_hashes" ON identity_repo_hashes
    FOR INSERT
    WITH CHECK (true);
CREATE POLICY "Allow public read identity_repo_hashes" ON identity_repo_hashes
    FOR SELECT
    USING (true);

-- EthicalMetrics pageviews (aggregated by minute, privacy-preserving)
CREATE TABLE IF NOT EXISTS ethicalmetrics_pageviews (
    site_key TEXT NOT NULL,
    bucket TEXT NOT NULL,
    pageviews BIGINT NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (site_key, bucket)
);

CREATE INDEX IF NOT EXISTS idx_ethicalmetrics_pageviews_site_key ON ethicalmetrics_pageviews(site_key);

ALTER TABLE ethicalmetrics_pageviews ENABLE ROW LEVEL SECURITY;

CREATE POLICY "Allow anonymous upsert pageviews" ON ethicalmetrics_pageviews
    FOR ALL
    USING (true)
    WITH CHECK (true);

-- Atomic increment function for EthicalMetrics pageviews
DROP FUNCTION IF EXISTS increment_pageviews(text, text);
CREATE FUNCTION increment_pageviews(p_sitekey text, p_bucket text)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
AS $$
BEGIN
    INSERT INTO ethicalmetrics_pageviews (site_key, bucket, pageviews)
    VALUES (p_sitekey, p_bucket, 1)
    ON CONFLICT (site_key, bucket)
    DO UPDATE SET pageviews = ethicalmetrics_pageviews.pageviews + 1;
END;
$$;

GRANT EXECUTE ON FUNCTION increment_pageviews(text, text) TO anon, authenticated, service_role;

-- Public repositories created through gitGost. The owner is the identity token
-- hash; the forge owner is the service account holding the repository. RLS is
-- enabled with no policies, so only the server's service key can access rows.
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

CREATE INDEX IF NOT EXISTS idx_anonymous_repos_owner ON anonymous_repos(owner_token_hash) WHERE deleted_at IS NULL;

ALTER TABLE anonymous_repos ENABLE ROW LEVEL SECURITY;

-- Commit mapping for repositories gitGost owns: each client commit that was
-- published is recorded with the anonymized commit that replaced it, so later
-- pushes extend the remote history instead of rewriting it.
CREATE TABLE IF NOT EXISTS anonymous_repo_commits (
    repo_id TEXT NOT NULL REFERENCES anonymous_repos(id) ON DELETE CASCADE,
    original_sha TEXT NOT NULL,
    anonymized_sha TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (repo_id, original_sha)
);

ALTER TABLE anonymous_repo_commits ENABLE ROW LEVEL SECURITY;

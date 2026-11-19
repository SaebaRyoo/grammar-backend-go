CREATE TABLE IF NOT EXISTS app_users (
 id uuid PRIMARY KEY, email text NOT NULL UNIQUE, name text NOT NULL,
 password_hash text NOT NULL, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS auth_sessions (
 token_hash text PRIMARY KEY, user_id uuid NOT NULL REFERENCES app_users(id) ON DELETE CASCADE,
 expires_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS auth_sessions_expiry ON auth_sessions(expires_at);
CREATE TABLE IF NOT EXISTS grammar_rules (
 id integer PRIMARY KEY, slug text NOT NULL UNIQUE, title text NOT NULL, level text NOT NULL, content jsonb NOT NULL
);
CREATE TABLE IF NOT EXISTS grammar_sections (
 id text PRIMARY KEY, rule_id integer NOT NULL REFERENCES grammar_rules(id) ON DELETE CASCADE,
 title text NOT NULL, content_html text NOT NULL, position integer NOT NULL
);
CREATE TABLE IF NOT EXISTS learning_materials (
 slug text PRIMARY KEY, title text NOT NULL, level text NOT NULL, content jsonb NOT NULL
);
CREATE TABLE IF NOT EXISTS training_scenes (
 id text PRIMARY KEY, label text NOT NULL, description text NOT NULL
);
CREATE TABLE IF NOT EXISTS training_sessions (
 id uuid PRIMARY KEY, owner_key text NOT NULL, user_id uuid REFERENCES app_users(id) ON DELETE SET NULL,
 rule_ids integer[] NOT NULL, section_ids text[] NOT NULL,
 scene text NOT NULL, custom_scene text NOT NULL DEFAULT '',
 provider text NOT NULL CHECK (provider IN ('bank','deepseek','openai')),
 created_at timestamptz NOT NULL DEFAULT now(), completed_at timestamptz
);
CREATE INDEX IF NOT EXISTS training_owner_created ON training_sessions(owner_key, created_at DESC);
CREATE TABLE IF NOT EXISTS training_questions (
 id uuid PRIMARY KEY, session_id uuid NOT NULL REFERENCES training_sessions(id) ON DELETE CASCADE,
 position integer NOT NULL, rule_id integer NOT NULL REFERENCES grammar_rules(id),
 section_id text NOT NULL REFERENCES grammar_sections(id), sentence text NOT NULL,
 options jsonb NOT NULL, answer integer NOT NULL CHECK (answer >= 0 AND answer < 4), explanation text NOT NULL,
 UNIQUE(session_id, position)
);
CREATE TABLE IF NOT EXISTS training_attempts (
 session_id uuid NOT NULL REFERENCES training_sessions(id) ON DELETE CASCADE,
 question_id uuid NOT NULL REFERENCES training_questions(id) ON DELETE CASCADE,
 choice integer NOT NULL CHECK (choice >= 0 AND choice < 4), correct boolean NOT NULL,
 answered_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(session_id,question_id)
);

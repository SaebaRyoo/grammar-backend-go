CREATE TABLE admin_members (
    user_id uuid PRIMARY KEY REFERENCES app_users(id) ON DELETE CASCADE,
    granted_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE featured_rules (
    rule_id integer PRIMARY KEY REFERENCES grammar_rules(id) ON DELETE CASCADE,
    featured_at timestamptz NOT NULL DEFAULT now(),
    featured_by uuid REFERENCES app_users(id) ON DELETE SET NULL
);

CREATE TABLE analytics_web_events (
    event_id uuid PRIMARY KEY,
    event_type text NOT NULL CHECK (event_type IN ('page_view', 'featured_click')),
    owner_key text NOT NULL,
    page text NOT NULL,
    rule_id integer REFERENCES grammar_rules(id) ON DELETE SET NULL,
    occurred_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX analytics_web_time ON analytics_web_events(occurred_at DESC);
CREATE INDEX analytics_web_owner_time ON analytics_web_events(owner_key, occurred_at DESC);
CREATE INDEX training_created_time ON training_sessions(created_at DESC);
CREATE INDEX training_completed_time ON training_sessions(completed_at DESC) WHERE completed_at IS NOT NULL;
CREATE INDEX training_answered_time ON training_attempts(answered_at DESC);
CREATE INDEX lesson_answered_time ON lesson_check_attempts(answered_at DESC);
CREATE INDEX app_users_created_time ON app_users(created_at DESC);

-- Derive successful business events from their committed, idempotent facts.
-- Historical exercises remain visible after their question bodies expire.
CREATE VIEW operations_events AS
    SELECT event_id, event_type, owner_key, occurred_at, page AS detail, rule_id
    FROM analytics_web_events
    UNION ALL
    SELECT id, 'sign_up', 'user:' || id::text, created_at, '', NULL FROM app_users
    UNION ALL
    SELECT id, 'training_start', owner_key, created_at, provider, NULL FROM training_sessions
    UNION ALL
    SELECT id, 'training_complete', owner_key, completed_at, provider, NULL
    FROM training_sessions WHERE completed_at IS NOT NULL
    UNION ALL
    SELECT a.question_id, 'training_answer', s.owner_key, a.answered_at,
           CASE WHEN a.correct THEN 'correct' ELSE 'incorrect' END, a.rule_id
    FROM training_attempts a JOIN training_sessions s ON s.id = a.session_id
    UNION ALL
    SELECT md5(a.owner_key || a.attempt_id::text)::uuid, 'lesson_check', a.owner_key,
           a.answered_at, '', sec.rule_id
    FROM lesson_check_attempts a JOIN grammar_sections sec ON sec.id = a.section_id;

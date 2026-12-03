CREATE TABLE billing_prices (
    id uuid PRIMARY KEY,
    provider text NOT NULL CHECK (provider IN ('deepseek','openai')),
    model text NOT NULL,
    batch_prices jsonb NOT NULL CHECK (jsonb_typeof(batch_prices)='array' AND jsonb_array_length(batch_prices)=5),
    currency text NOT NULL CHECK (currency IN ('CNY','USD')),
    input_rate_micros bigint CHECK (input_rate_micros BETWEEN 0 AND 10000000000),
    cached_rate_micros bigint CHECK (cached_rate_micros BETWEEN 0 AND 10000000000),
    output_rate_micros bigint CHECK (output_rate_micros BETWEEN 0 AND 10000000000),
    note text NOT NULL,
    created_by uuid REFERENCES app_users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    CHECK ((input_rate_micros IS NULL AND cached_rate_micros IS NULL AND output_rate_micros IS NULL)
        OR (input_rate_micros IS NOT NULL AND cached_rate_micros IS NOT NULL AND output_rate_micros IS NOT NULL))
);
CREATE INDEX billing_prices_current ON billing_prices(provider,created_at DESC,id DESC);
INSERT INTO billing_prices(id,provider,model,batch_prices,currency,note) VALUES
 ('f0000000-0000-4000-8000-000000000001','deepseek','*','[2,4,6,8,10]','CNY','示例试算价，待成本验证'),
 ('f0000000-0000-4000-8000-000000000002','openai','*','[2,4,6,8,10]','USD','示例试算价，待成本验证');

CREATE TABLE billing_quotes (
    id uuid PRIMARY KEY,
    owner_key text NOT NULL,
    user_id uuid REFERENCES app_users(id) ON DELETE SET NULL,
    session_id uuid NOT NULL,
    input_hash text NOT NULL,
    price_id uuid NOT NULL REFERENCES billing_prices(id),
    model text NOT NULL,
    start_position integer NOT NULL CHECK (start_position>=0),
    target_count integer NOT NULL CHECK (target_count BETWEEN 3 AND 50),
    max_credits integer NOT NULL CHECK (max_credits>=0),
    expires_at timestamptz NOT NULL DEFAULT now()+interval '15 minutes',
    created_at timestamptz NOT NULL DEFAULT now(),
    CHECK (start_position<target_count)
);
CREATE INDEX billing_quotes_owner ON billing_quotes(owner_key,created_at DESC);
CREATE TABLE billing_runs (
    id uuid PRIMARY KEY REFERENCES billing_quotes(id),
    session_id uuid NOT NULL,
    owner_key text NOT NULL,
    user_id uuid REFERENCES app_users(id) ON DELETE SET NULL,
    target_count integer NOT NULL,
    delivered_position integer NOT NULL,
    settled_credits integer NOT NULL DEFAULT 0 CHECK (settled_credits>=0),
    remaining_credits integer NOT NULL CHECK (remaining_credits>=0),
    released_credits integer NOT NULL DEFAULT 0 CHECK (released_credits>=0),
    status text NOT NULL CHECK (status IN ('active','completed','released')),
    release_reason text NOT NULL DEFAULT '',
    expires_at timestamptz NOT NULL DEFAULT now()+interval '24 hours',
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX billing_run_active ON billing_runs(session_id) WHERE status='active';
CREATE INDEX billing_runs_owner ON billing_runs(owner_key,created_at DESC);
CREATE TABLE billing_ledger (
    id uuid PRIMARY KEY,
    run_id uuid NOT NULL REFERENCES billing_runs(id),
    session_id uuid NOT NULL,
    owner_key text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('reserve','consume','release')),
    credits integer NOT NULL CHECK (credits>=0),
    start_position integer,
    question_count integer NOT NULL DEFAULT 0,
    reason text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX billing_once_per_batch ON billing_ledger(session_id,start_position) WHERE kind='consume';
CREATE UNIQUE INDEX billing_once_per_run ON billing_ledger(run_id,kind) WHERE kind IN ('reserve','release');
CREATE INDEX billing_ledger_owner ON billing_ledger(owner_key,created_at DESC,id DESC);
CREATE TABLE billing_usage (
    id uuid PRIMARY KEY,
    run_id uuid NOT NULL REFERENCES billing_runs(id),
    session_id uuid NOT NULL,
    start_position integer NOT NULL,
    provider text NOT NULL,
    model text NOT NULL,
    attempt integer NOT NULL,
    prompt_tokens integer,
    cached_tokens integer,
    output_tokens integer,
    currency text NOT NULL,
    cost_price_id uuid REFERENCES billing_prices(id),
    cost_micros bigint,
    outcome text NOT NULL CHECK (outcome IN ('network_error','http_error','invalid','accepted')),
    delivered boolean NOT NULL DEFAULT false,
    http_status integer NOT NULL DEFAULT 0,
    finish_reason text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX billing_usage_time ON billing_usage(created_at DESC,id DESC);
CREATE INDEX billing_usage_batch ON billing_usage(session_id,start_position,created_at DESC);

-- Keep only the input needed to restart unfinished work. Successful responses
-- are read from the owned session/practice so their normal retention applies.
CREATE TABLE ai_jobs (
    id uuid PRIMARY KEY,
    owner_key text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('training','refill','expression','feedback')),
    resource text NOT NULL,
    request_hash text NOT NULL,
    payload jsonb,
    state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','running','done','failed')),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    lease_id uuid,
    lease_until timestamptz,
    slots integer NOT NULL DEFAULT 0,
    finished_at timestamptz,
    status integer,
    result_id uuid,
    error_code text,
    error_message text,
    CHECK ((state='running') = (lease_until IS NOT NULL AND lease_id IS NOT NULL AND slots>0)),
    CHECK ((state IN ('done','failed')) = (finished_at IS NOT NULL AND payload IS NULL))
);
CREATE UNIQUE INDEX ai_jobs_active_resource ON ai_jobs(resource) WHERE finished_at IS NULL;
CREATE INDEX ai_jobs_fifo ON ai_jobs(created_at,id) WHERE finished_at IS NULL;
CREATE INDEX ai_jobs_owner ON ai_jobs(owner_key);
CREATE INDEX ai_jobs_retention ON ai_jobs(finished_at) WHERE finished_at IS NOT NULL;

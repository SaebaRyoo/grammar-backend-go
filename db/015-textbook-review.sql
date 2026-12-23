ALTER TABLE ai_jobs DROP CONSTRAINT ai_jobs_kind_check;
ALTER TABLE ai_jobs ADD CONSTRAINT ai_jobs_kind_check
    CHECK (kind IN ('training','refill','expression','feedback','vocabulary','textbook'));

-- A textbook check has no training session. Its feedback expires with its ticket.
ALTER TABLE ai_jobs ADD COLUMN textbook_result jsonb;

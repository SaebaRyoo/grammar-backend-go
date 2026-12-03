ALTER TABLE app_users ADD COLUMN needs_followup boolean NOT NULL DEFAULT false;
CREATE INDEX learners_followup_created ON app_users(created_at DESC,id) WHERE needs_followup;

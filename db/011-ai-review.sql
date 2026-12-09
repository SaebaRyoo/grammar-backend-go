ALTER TABLE billing_usage
    ADD COLUMN purpose text NOT NULL DEFAULT 'generation',
    ADD COLUMN validation_error text NOT NULL DEFAULT '';
ALTER TABLE billing_usage
    ADD CONSTRAINT billing_usage_purpose CHECK (purpose IN ('generation', 'review'));

ALTER TABLE app_users
  ADD COLUMN unlimited_credits boolean NOT NULL DEFAULT false;

-- Keep each accepted quote's entitlement snapshot alongside its locked price.
ALTER TABLE billing_quotes
  ADD COLUMN unlimited_credits boolean NOT NULL DEFAULT false;

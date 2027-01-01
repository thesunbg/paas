-- A hostname belongs to the team that proved it in DNS. Claims without a proof are kept
-- but never served, and do not keep the name from its owner. Domains from before this are
-- taken as proven; the default keeps inserts of a previous version working the same way.
ALTER TABLE domains ADD COLUMN verified_at TIMESTAMPTZ DEFAULT now();
UPDATE domains SET verified_at = created_at;
ALTER TABLE domains DROP CONSTRAINT domains_hostname_key;
CREATE UNIQUE INDEX domains_verified_hostname ON domains (hostname) WHERE verified_at IS NOT NULL;
CREATE UNIQUE INDEX domains_service_hostname ON domains (service_id, hostname);
CREATE INDEX domains_hostname ON domains (hostname);

-- Reserved but not served yet: apps whose first visitor becomes the administrator.
ALTER TABLE domains ADD COLUMN published BOOLEAN NOT NULL DEFAULT true;

-- What a team publishes in DNS to prove a hostname.
ALTER TABLE teams ADD COLUMN domain_token TEXT NOT NULL DEFAULT encode(gen_random_bytes(16), 'hex');

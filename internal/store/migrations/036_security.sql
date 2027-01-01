-- Whether the holder of an account has proven to own its email address: by a
-- verified sign-in provider, or because an administrator created or confirmed
-- the account. Only such accounts are linked to an identity by email alone.
ALTER TABLE users ADD COLUMN email_verified BOOLEAN NOT NULL DEFAULT false;
UPDATE users u SET email_verified = true FROM oidc_identities i WHERE i.user_id = u.id AND lower(i.email) = u.email;

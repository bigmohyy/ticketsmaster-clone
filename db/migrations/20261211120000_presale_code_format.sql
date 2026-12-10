-- +goose Up
-- Presale codes are stored in one strict form (decided 2026-12-11, step 4
-- build step 7's fourth review, option (a)): upper-case ASCII letters,
-- digits and dashes, 1 to 100 characters (the holds' maxPresaleCodeLength);
-- no whitespace of any kind, no lower case, not blank. The holds keep
-- trimming and upper-casing what fans type before comparing
-- (normalizePresaleCode), so a stored code and a typed one always compare
-- in the same form, and the one-release-per-code constraint
-- (release_windows_presale_code_one_release) compares stored codes that
-- are already in it. NULL is a public window.
ALTER TABLE release_windows
ADD CONSTRAINT release_windows_presale_code_format CHECK (presale_code ~ '^[A-Z0-9-]{1,100}$');

-- +goose Down
ALTER TABLE release_windows
DROP CONSTRAINT release_windows_presale_code_format;

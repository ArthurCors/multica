-- Validate the origin_type CHECK added NOT VALID in 784. Running it as its own
-- migration keeps the scanned lock off the ALTER TABLE that added the value:
-- VALIDATE CONSTRAINT takes SHARE UPDATE EXCLUSIVE, which readers and writers
-- run straight through.
ALTER TABLE issue VALIDATE CONSTRAINT issue_origin_type_check;

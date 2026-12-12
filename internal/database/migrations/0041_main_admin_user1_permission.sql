-- go-pugleaf: user ID 1 is no longer admin by its ID alone (Gemini audit H-02, 2026-12-11).
-- Until now isAdmin (web) and usermgr treated user 1 as admin without a permission row, so
-- whoever registered first on a fresh install became admin. Existing installs keep their
-- admin: user 1 gets the 'admin' permission here, if it exists and does not have it yet.
-- New installs create the admin with: usermgr -create -username <name> -email <mail> -admin
INSERT INTO user_permissions (user_id, permission)
SELECT 1, 'admin' WHERE EXISTS (SELECT 1 FROM users WHERE id = 1)
  AND NOT EXISTS (SELECT 1 FROM user_permissions WHERE user_id = 1 AND permission = 'admin');

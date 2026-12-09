-- 095_control_luxd_sockets.sql — luxd's open file descriptors and the
-- runner WebSockets its hub holds, on its control samples: a socket leak
-- shows as the first growing away from the second long before it shows in
-- RSS. NULL where unknown: older samples, and fds off Linux (no /proc).

ALTER TABLE control_samples
  ADD COLUMN luxd_fds       bigint,      -- entries in /proc/self/fd
  ADD COLUMN runner_sockets int;         -- runner WebSockets in luxd's hub

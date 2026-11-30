UPDATE sync_jobs SET status = 'pending', updated_at = now() WHERE status = 'deferred';
DROP TABLE sync_job_deliveries;

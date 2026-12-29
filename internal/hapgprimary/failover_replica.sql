SELECT system_identifier::text, pg_is_in_recovery(),
       current_setting('transaction_read_only'), ssl,
       pg_get_wal_replay_pause_state(), timeline_id,
       (pg_last_wal_replay_lsn() - '0/0'::pg_lsn)::text,
       (extract(epoch FROM pg_postmaster_start_time()) * 1000000)::bigint,
       current_setting('primary_conninfo'),
       (SELECT status FROM pg_stat_wal_receiver),
       (SELECT received_tli FROM pg_stat_wal_receiver),
       (SELECT sender_host FROM pg_stat_wal_receiver),
       (SELECT sender_port FROM pg_stat_wal_receiver),
       (SELECT conninfo FROM pg_stat_wal_receiver)
FROM pg_control_system(), pg_control_checkpoint(), pg_stat_ssl
WHERE pid = pg_backend_pid()

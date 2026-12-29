# Run only Postgrex. Starting Supavisor during a preflight would open pool
# listeners and could undo the drain that the maintenance caller established.
try do
  required = fn key ->
    value = System.fetch_env!(key)
    true = byte_size(value) > 0
    value
  end
  external = required.("POOLER_TENANT_ID")
  expected = required.("HA_EXPECT_TENANT_ID")
  database = required.("POSTGRES_DB")
  host = required.("POSTGRES_HOST")
  true = Regex.match?(~r/\A[a-zA-Z0-9][a-zA-Z0-9.-]*\z/, host)
  port = String.to_integer(required.("POSTGRES_PORT"))
  true = port in 1..65535
  %URI{host: ^host, port: ^port, path: "/_supabase", scheme: "ecto", query: nil, fragment: nil, userinfo: credentials} =
    URI.parse(required.("DATABASE_URL"))
  [username, password] = String.split(credentials, ":", parts: 2)
  true = username != "" and password != ""

  {:ok, _} = Application.ensure_all_started(:postgrex)
  {:ok, conn} = Postgrex.start_link(hostname: host, port: port, database: "_supabase",
    username: URI.decode(username), password: URI.decode(password),
    connect_timeout: 3000, timeout: 5000, backoff_type: :stop, sync_connect: true)
  try do
    {:ok, :verified} = Postgrex.transaction(conn, fn tx ->
      # Check the session default separately from the forced read-only mode.
      # This is a point-in-time role check and never attempts a test write.
      Postgrex.query!(tx, "SET TRANSACTION READ ONLY", [])
      result = Postgrex.query!(tx, """
        SELECT id::text, db_host, db_port, db_database
        FROM _supavisor.tenants
        WHERE external_id = $1 AND NOT pg_is_in_recovery()
          AND current_setting('default_transaction_read_only') = 'off'
          AND current_setting('transaction_read_only') = 'on'
        """, [external])
      [[^expected, ^host, ^port, ^database]] = result.rows
      :verified
    end)
  after
    GenServer.stop(conn)
  end
catch
  _, _ -> raise "Supavisor tenant verification failed; check writer and tenant identity"
end

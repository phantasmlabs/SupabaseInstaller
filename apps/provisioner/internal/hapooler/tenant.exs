alias Supavisor.{Repo, Tenants}

# Never let Ecto changesets, URLs or failed pattern matches reach the console.
try do
  required = fn key ->
    value = System.fetch_env!(key)
    true = byte_size(value) > 0
    value
  end
  endpoint = fn host_key, port_key ->
    host = required.(host_key)
    true = Regex.match?(~r/\A[a-zA-Z0-9][a-zA-Z0-9.-]*\z/, host)
    port = String.to_integer(required.(port_key))
    true = port in 1..65535
    {host, port}
  end

  external = required.("POOLER_TENANT_ID")
  database = required.("POSTGRES_DB")
  {host, port} = target = endpoint.("POSTGRES_HOST", "POSTGRES_PORT")
  %URI{host: ^host, port: ^port, path: "/_supabase", scheme: "ecto", query: nil, fragment: nil} =
    URI.parse(required.("DATABASE_URL"))

  expected =
    case operation do
      :bootstrap -> nil
      :move ->
        "yes" = required.("HA_POOL_DRAINED")
        {required.("HA_EXPECT_TENANT_ID"), endpoint.("HA_PREVIOUS_HOST", "HA_PREVIOUS_PORT")}
    end

  {:ok, _} = Application.ensure_all_started(:supavisor)
  {:ok, :verified} = Repo.transaction(fn ->
    # Serialize first creation as well as subsequent operations from multiple
    # replicas. Lock the actual row before checking the expected destination.
    Repo.query!("SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))", [external])
    fetch = fn ->
      Repo.query!("SELECT id::text, db_host, db_port, db_database FROM _supavisor.tenants WHERE external_id = $1 FOR UPDATE", [external]).rows
    end
    current = fetch.()
    id =
      case {operation, current} do
        {:bootstrap, rows} ->
          true = (rows == [] or match?([[_id, ^host, ^port, ^database]], rows))
          %{rows: [[ver]]} = Repo.query!("select version()")
          {:ok, version} = Supavisor.Helpers.parse_pg_version(ver)
          params = %{
            "external_id" => external, "db_host" => host, "db_port" => port,
            "db_database" => database, "require_user" => false,
            "auth_query" => "SELECT * FROM pgbouncer.get_auth($1)",
            "default_max_clients" => required.("POOLER_MAX_CLIENT_CONN"),
            "default_pool_size" => required.("POOLER_DEFAULT_POOL_SIZE"),
            "default_parameter_status" => %{"server_version" => version},
            "users" => [%{
              "db_user" => "pgbouncer", "db_password" => required.("POSTGRES_PASSWORD"),
              "mode_type" => required.("POOLER_POOL_MODE"),
              "pool_size" => required.("POOLER_DEFAULT_POOL_SIZE"), "is_manager" => true
            }]
          }
          case rows do
            [] ->
              {:ok, %{id: created}} = Tenants.create_tenant(params)
              created
            [[existing, _, _, _]] ->
              %{id: ^existing} = tenant = Tenants.get_tenant_by_external_id(external)
              keys = ["default_max_clients", "default_pool_size", "users"]
              {:ok, %{id: ^existing}} = Tenants.update_tenant(tenant, Map.take(params, keys))
              existing
          end

        {:move, [[existing, old_host, old_port, ^database]]} ->
          {^existing, previous} = expected
          case {old_host, old_port} do
            ^target -> :ok
            ^previous ->
              %{id: ^existing} = tenant = Tenants.get_tenant_by_external_id(external)
              {:ok, %{id: ^existing}} = Tenants.update_tenant(tenant, %{"db_host" => host, "db_port" => port})
          end
          existing
      end
    [[^id, ^host, ^port, ^database]] = fetch.()
    :verified
  end)
catch
  _, _ -> raise "Supavisor tenant operation failed; verify writer, tenant identity and drain state"
end

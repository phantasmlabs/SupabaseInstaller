alias Supavisor.{Repo, Tenants}
host = System.fetch_env!("POSTGRES_HOST")
ca = "/etc/pg-ca.crt"
[{:Certificate, ca_der, _}] = :public_key.pem_decode(File.read!(ca))
tls = [verify: :verify_peer, cacertfile: String.to_charlist(ca), server_name_indication: String.to_charlist(host)]
opts = Application.fetch_env!(:supavisor, Repo) |> Keyword.merge(ssl: tls, ssl_opts: tls)
Application.put_env(:supavisor, Repo, opts, persistent: true)
Supavisor.Release.migrate()
{:ok, _} = Application.ensure_all_started(:supavisor)
external = System.fetch_env!("POOLER_TENANT_ID")
try do
  {:ok, :ready} = Repo.transaction(fn ->
    Repo.query!("SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))", [external])
    %{rows: [[ver]]} = Repo.query!("SELECT version()")
    {:ok, version} = Supavisor.Helpers.parse_pg_version(ver)
    size = System.fetch_env!("POOLER_DEFAULT_POOL_SIZE")
    params = %{
      "external_id" => external, "db_host" => host, "db_port" => 5432,
      "db_database" => "postgres", "require_user" => true,
      "upstream_ssl" => true, "upstream_verify" => "peer", "upstream_tls_ca" => ca_der,
      "default_max_clients" => System.fetch_env!("POOLER_MAX_CLIENT_CONN"),
      "default_pool_size" => size, "default_parameter_status" => %{"server_version" => version},
      "users" => [%{"db_user" => "authenticator", "db_password" => System.fetch_env!("POSTGRES_PASSWORD"),
        "mode_type" => "transaction", "pool_size" => size, "is_manager" => true}]
    }
    case Tenants.get_tenant_by_external_id(external) do
      nil ->
        case Tenants.create_tenant(params) do
          {:ok, _} -> :ok
          _ -> raise "tenant setup failed"
        end
      %{id: tenant_id, db_host: ^host, db_port: 5432, db_database: "postgres",
        require_user: true, upstream_ssl: true, upstream_verify: :peer,
        users: [%{id: user_id, db_user: "authenticator", db_user_alias: "authenticator",
          is_manager: true} = user]} = tenant ->
        # Each seat has its own tenant. The new CA already authenticated Repo.
        # Reconcile only credentials, never adopt another host, identity or role.
        if tenant.upstream_tls_ca != ca_der do
          {:ok, %{id: ^tenant_id}} = Tenants.update_tenant(tenant, %{"upstream_tls_ca" => ca_der})
        end
        password = System.fetch_env!("POSTGRES_PASSWORD")
        if user.db_password != password do
          {:ok, %{id: ^user_id}} = Tenants.update_user(user, %{"db_user_alias" => "authenticator",
            "db_user" => "authenticator", "db_password" => password})
        end
        %{id: ^tenant_id, users: [%{id: ^user_id, db_password: ^password}]} =
          Tenants.get_tenant_by_external_id(external)
    end
    %{rows: [[true]]} = Repo.query!("""
    SELECT db_host=$2 AND db_port=5432 AND db_database='postgres' AND require_user
      AND upstream_ssl AND upstream_verify='peer' AND upstream_tls_ca=$3
      AND default_pool_size=$4 AND default_max_clients=$5
    FROM _supavisor.tenants WHERE external_id=$1
    """, [external, host, ca_der, String.to_integer(size), String.to_integer(System.fetch_env!("POOLER_MAX_CLIENT_CONN"))])
    :ready
  end)
catch
  _, _ -> raise "Supavisor identity reconciliation failed"
end
File.write!("/tmp/tenant-ready", external)
Process.sleep(:infinity)

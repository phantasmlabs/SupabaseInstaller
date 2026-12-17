# Fixture only. No live tenant or target is accepted as an input.
"lab" = System.fetch_env!("POOLER_TENANT_ID")
"writer" = System.fetch_env!("POSTGRES_HOST")
{:ok, _} = Application.ensure_all_started(:supavisor)
alias Supavisor.Tenants
fetch = fn -> Tenants.get_tenant_by_external_id("lab") end
original = fetch.()
%{id: id, db_host: "pg-a", db_database: "postgres"} = original
true = not is_nil(id)

# Only replace the specific original address, before starting any pool.
# Repeat the step to prove that an already migrated tenant needs no write.
for stage <- [:migrate, :retry] do
  case {stage, fetch.()} do
    {:migrate, %{id: ^id, db_host: "pg-a"} = old} ->
      {:ok, %{id: ^id}} = Tenants.update_tenant(old, %{"db_host" => "writer"})

    {:retry, %{id: ^id, db_host: "writer"}} -> :ok
  end
  %{id: ^id, db_host: "writer", db_database: "postgres"} = current = fetch.()
  keys = [:external_id, :db_port, :default_max_clients, :default_pool_size, :auth_query]
  true = Map.take(current, keys) == Map.take(original, keys)
end

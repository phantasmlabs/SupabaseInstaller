import secrets

db = psycopg2.connect(host="/tmp", dbname="_supabase", user="supabase_admin")
pw = secrets.token_urlsafe(32)
pool = derive(pw, "ha-pool-meta", "b" * 64)
with db, db.cursor() as c:
    c.execute("SET LOCAL password_encryption='md5'")
    for role in ("authenticator", "supabase_auth_admin", "supabase_storage_admin"):
        c.execute(sql.SQL("CREATE ROLE {} LOGIN PASSWORD %s").format(sql.Identifier(role)), (pw,))
    c.execute("CREATE SCHEMA _supavisor")
    c.execute("CREATE TABLE _supavisor.foreign_data(n int)")
try:
    with db, db.cursor() as c:
        migrate(c, pw, pool, True)
    raise AssertionError("foreign schema accepted")
except SystemExit as e:
    assert e.code == 1
with db, db.cursor() as c:
    c.execute("DROP TABLE _supavisor.foreign_data")
db.set_session(readonly=True)
with db, db.cursor() as c:
    assert migrate(c, pw, pool, False) == "upgrade-required"
db.set_session(readonly=False)
with db.cursor() as c:
    assert migrate(c, pw, pool, True) == "upgraded"
    db.rollback()
    assert migrate(c, pw, pool, False) == "upgrade-required"
    assert migrate(c, pw, pool, True) == "upgraded"
    assert migrate(c, pw, pool, False) == "ready"
    db.commit()
    assert migrate(c, pw, pool, True) == "ready"
    c.execute("SELECT count(*) FROM pg_authid WHERE rolpassword LIKE 'SCRAM-SHA-256$%'")
    assert c.fetchone() == (4,)
    c.execute("ALTER ROLE ha_pool_meta SUPERUSER")
    try:
        migrate(c, pw, pool, True)
        raise AssertionError("privileged role accepted")
    except SystemExit as e:
        assert e.code == 1
db.rollback()

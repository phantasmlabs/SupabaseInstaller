//go:build integration

package httpapi

import (
	"os"
	"strconv"
	"supabase-manager/internal/contracts"
	"testing"
)

// Only the disposable, newly seeded primary, after both WAL streams are healthy.
// Keep the signing key, marker and Patroni password inside the fixture.
func checkLiveSigningUpgrade(t *testing.T, p contracts.HAPrimary) {
	t.Helper()
	read := func(name string) string {
		data, err := os.ReadFile("../../../../internal/hapgprimary/" + name + ".py")
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	script := read("rest") + "\nbody=" + strconv.Quote(read("signing")) + `
import io, hashlib, secrets, psycopg2
auth=json.load(open('/run/supabase-ha/patroni.json'))['postgresql']['authentication']['superuser']
def sql(query,args=()):
    db=psycopg2.connect(host='/var/run/postgresql',user=auth["username"],password=auth["password"],dbname="postgres")
    try:
        with db, db.cursor() as cur:
            cur.execute(query,args)
            if cur.description:
                return cur.fetchone()
    finally:
        db.close()
identity="SELECT current_setting('sbi.ha_jwt_v1',true), current_setting('app.settings.jwt_secret',true)"
original,old=sql(identity)
if not original or old is not None or sql("SELECT system_identifier::text FROM pg_control_system()")!=(sys.argv[1],):
    sys.exit(2)
def verify(key,expected,accept):
    salt=secrets.token_hex(16)
    digest=hashlib.sha256((salt+":"+key).encode()).hexdigest()
    sys.stdin=io.StringIO(expected+"\n"+salt+"\n"+digest+"\n")
    try:
        exec(body,dict(globals()))
    except SystemExit as e:
        if e.code==1 and not accept:
            return
        raise
    if not accept:
        sys.exit(3)
key=secrets.token_hex(32)
wrong=secrets.token_hex(32)
verify(key,original,True)
verify(key,wrong,False)
try:
    sql("ALTER DATABASE postgres RESET sbi.ha_jwt_v1")
    verify(key,original,False)
    sql("ALTER DATABASE postgres SET app.settings.jwt_secret TO %s",(key,))
    verify(wrong,original,False)
    if sql(identity)!=(None,key):
        sys.exit(4)
    verify(key,original,True)
    if sql(identity)!=(original,key):
        sys.exit(5)
    verify(wrong,original,False)
finally:
    sql("ALTER DATABASE postgres RESET app.settings.jwt_secret")
    sql("ALTER DATABASE postgres SET sbi.ha_jwt_v1 TO %s",(original,))
if sql(identity)!=(original,None):
    sys.exit(6)
`
	if _, err := fixtureDocker("exec", "sbi-ha-"+p.ServerID+"-pg-a", "python3", "-c", script, p.SystemID, "pg-a"); err != nil {
		t.Fatal("Patroni primary signing migration or rejection failed", err)
	}
	t.Log("Patroni signing migration verified, rejected missing and contradictory evidence")
}

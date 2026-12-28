"""Synthetic legacy CREATE histories using the real SQLite migration sequence."""
import base64
from contextlib import closing
import os
from pathlib import Path
import sqlite3
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch, Mock

sys.path.insert(0,str(Path(__file__).resolve().parent))
import installer_history as history
import installer_host as host
import installer_compose as compose

ROOT = Path(__file__).resolve().parents[2]
STARTS = {name:"2025-09-04T05:00:00.000000123Z" for name in ("manager","provisioner")}
BEFORE = "2025-08-01T00:00:00.000Z"
AFTER = "2025-09-01T00:00:00.000Z"
FIRST = "A"*23+"0"


def seed(path):
    conn = sqlite3.connect(path, isolation_level=None)
    conn.execute("PRAGMA journal_mode=WAL")
    conn.execute("PRAGMA foreign_keys=ON")
    for script in sorted((ROOT/"apps/manager/internal/store/migrations").glob("*.sql")):
        version = int(script.name[:3])
        if version > 64:
            break
        conn.executescript(script.read_text())
        conn.execute("INSERT OR REPLACE INTO schema_migrations VALUES(?,?)",
                     (version,BEFORE if version<=13 else AFTER))
        if version == 13:
            # Deleting a failed project detaches its rows. Migration 020
            # subsequently records a real target entry with all fields NULL.
            conn.execute("""INSERT INTO projects(id,name,slug,domain,site_url,status,health,
                supabase_version,preset,services_json,created_at,updated_at)
                VALUES ('gone','gone','gone','gone.invalid','https://gone.invalid','FAILED','UNKNOWN',
                'v1','compact','{}',?,?)""",(BEFORE,BEFORE))
            for i in range(7):
                op = FIRST[:-1]+str(i)
                def at(n):
                    return f"2025-08-02T12:0{i}:00.00000000{n}Z"
                message = "private failure "+str(i)
                conn.execute("""INSERT INTO operations(id,project_id,type,status,current_step,progress,error_code,
                    error_message,created_at,started_at) VALUES(?,'gone','CREATE','ROLLING_BACK','RECONCILE_RUNTIME',
                    35,'OPERATION_FAILED',?,?,?)""",(op,message,at(1),at(2)))
                for n,(kind,payload) in enumerate(history.expected_events(message),1):
                    conn.execute("INSERT INTO operation_events VALUES (?,?,?,?,?)",
                                 (op,n,kind,host.encode(payload).decode(),at(n)))
            conn.execute("DELETE FROM projects WHERE id='gone'")
    conn.execute("INSERT INTO admins VALUES ('owner','example','test-only',0,?,?)",(BEFORE,BEFORE))
    conn.execute("""INSERT INTO projects(id,name,slug,domain,site_url,status,health,supabase_version,preset,
        services_json,created_at,updated_at) VALUES ('shop','Shop','shop','shop.invalid','https://shop.invalid',
        'STOPPED','STOPPED','v1','compact','{}',?,?)""",(AFTER,AFTER))
    conn.execute("INSERT INTO project_deployments VALUES('shop','standalone','local',1,0)")
    conn.execute("""INSERT INTO project_configuration VALUES('shop','{"revision":1}',?)""",(AFTER,))
    return conn


class History(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.path = self.root/"manager.db"
        self.conn = seed(self.path)
        self.addCleanup(self.conn.close)
        self.before = self.scan()

    def scan(self):
        with closing(history.opened(self.path)) as db:
            return history.evidence(db,STARTS)

    def run_batch(self,check=lambda:None):
        history.close_batch(self.conn,STARTS,self.before,"a"*64,check)

    def test_archive_only_failed_create_history(self):
        self.assertEqual(len(self.before["records"]),7)
        self.assertNotIn(b"private",host.encode(self.before))
        self.assertNotIn(FIRST.encode(),host.encode(self.before))
        def all_data():
            return [s for s in self.conn.iterdump() if not
                    s.startswith(('INSERT INTO "operations"', 'INSERT INTO "operation_events"'))]
        original = all_data()
        saved = history.pending(self.conn)
        events = {r[0]:history.read_events(self.conn,r[0]) for r in saved}
        self.run_batch()
        self.assertEqual(all_data(),original)
        self.assertFalse(history.pending(self.conn))
        for row in saved:
            op = row[0]
            state = self.conn.execute("""SELECT id,project_id,type,status,current_step,progress,error_code,error_message,
                created_at,started_at,finished_at,compensation_phase,compensation_idempotency_key
                FROM operations WHERE id=?""",(op,)).fetchone()
            self.assertEqual(state[3],"FAILED")
            self.assertTrue(state[10])
            self.assertEqual(state[:3]+state[4:10]+state[11:], row[:3]+row[4:10]+row[11:])
            chain = history.read_events(self.conn,op)
            self.assertEqual(chain[:-1],events[op])
            self.assertEqual(chain[-1][:3],(10,history.EVENT,state[10]))
            self.assertEqual(host.decode(chain[-1][3])["rollbackOutcome"],"unknown")
        with self.assertRaises(host.Stop):
            self.run_batch()
        self.assertEqual(self.conn.execute("SELECT count(*) FROM operation_events").fetchone(),(70,))

    def test_escrow_source_must_match_every_historical_event(self):
        copy = self.root/"before.db"
        self.conn.execute("VACUUM INTO ?",(str(copy),))
        self.run_batch()
        at = self.conn.execute("SELECT finished_at FROM operations WHERE id=?",(FIRST,)).fetchone()[0]
        with closing(history.opened(copy)) as old:
            history.check_closure(old,self.conn,self.before,"a"*64,at)
            with self.assertRaises(host.Stop):
                history.check_closure(old,self.conn,self.before,"b"*64,at)
            self.conn.execute("UPDATE operation_events SET payload_json='{}' WHERE operation_id=? AND sequence=8",(FIRST,))
            with self.assertRaises(host.Stop):
                history.check_closure(old,self.conn,self.before,"a"*64,at)

    def test_refuse_one_conflicting_row_or_external_owner(self):
        operations = [
            "UPDATE operations SET project_id='shop' WHERE id=?",
            "UPDATE operations SET status='RUNNING' WHERE id=?",
            "UPDATE operations SET type='UPDATE_CONFIG' WHERE id=?",
            "UPDATE operations SET compensation_phase='cleanup' WHERE id=?",
            "UPDATE operations SET finished_at=created_at WHERE id=?",
            "UPDATE operation_targets SET generation=1 WHERE operation_id=?",
            "DELETE FROM operation_targets WHERE operation_id=?",
            "INSERT INTO operation_steps(operation_id,sequence,name,status) VALUES (?,1,'hold','RUNNING')",
            "INSERT INTO project_configuration_leases VALUES('shop',?,'x','y',1)",
            "INSERT INTO configuration_reservations VALUES ('local',1,'port','9000','shop',?,3,'x')",
            "UPDATE operation_events SET created_at='2025-08-02T12:00:00.000000001Z' WHERE sequence=9 AND operation_id=?",
            "UPDATE operation_events SET payload_json='{}' WHERE sequence=8 AND operation_id=?",
            "DELETE FROM operation_events WHERE operation_id=? AND sequence=3",
            "INSERT INTO operation_events VALUES(?,10,'ROLLBACK_COMPLETED','{}','2025-08-03T00:00:00Z')",
        ]
        for sql in operations:
            with self.subTest(sql=sql):
                self.conn.execute("SAVEPOINT damage")
                try:
                    self.conn.execute(sql,(FIRST,))
                    with self.assertRaises(host.Stop):
                        history.evidence(self.conn,STARTS)
                finally:
                    self.conn.execute("ROLLBACK TO damage")
                    self.conn.execute("RELEASE damage")
        with closing(history.opened(self.path)) as db, self.assertRaises(host.Stop):
            history.evidence(db,dict(STARTS,manager=BEFORE))
        self.assertEqual(self.scan(),self.before)

    def test_changed_evidence_and_lost_service_abort_all_writes(self):
        with self.assertRaises(host.Stop):
            self.run_batch(lambda:host.need(False,"restarted"))
        self.assertEqual(self.scan(),self.before)
        self.conn.execute("UPDATE projects SET slug='changed'")
        with self.assertRaises(host.Stop):
            self.run_batch()
        self.assertEqual(len(history.pending(self.conn)),7)
        self.assertEqual(self.conn.execute("SELECT count(*) FROM operation_events").fetchone(),(63,))

    def test_survey_automatically_reports_history_without_granting_approval(self):
        services = {k:[k+"-id",v] for k,v in STARTS.items()}
        with patch.object(compose,"Compose") as backend:
            svc = backend.return_value
            svc.db = self.path
            svc.describe.return_value = dict(candidate=False,services=services)
            report = compose.audit_compose(self.root,dict(project="manager"))
            self.assertEqual(report,dict(authorized=False,history=self.before["records"],nextAction="history-plan"))
            self.assertEqual(self.scan(),self.before)
            svc.stop.assert_not_called()
            self.conn.execute("UPDATE operations SET status='RUNNING' WHERE id=?",(FIRST,))
            with self.assertRaises(host.Stop):
                compose.audit_compose(self.root,dict(project="manager"))

    @unittest.skipUnless(os.environ.get("SBI_HISTORY_TEST_KIT"),"requires a matching native Manager binary")
    def test_live_plan_encrypted_preimage_and_approval(self):
        kit = Path(os.environ["SBI_HISTORY_TEST_KIT"])
        profile = self.root/"survey.json"
        target = dict(project="manager")
        profile.write_bytes(host.encode(target))
        services = {k:[k+"-id",v] for k,v in STARTS.items()}
        svc = Mock(db=self.path,host=SimpleNamespace(kit=kit,target=target),
                   env={"MASTER_ENCRYPTION_KEY":base64.b64encode(os.urandom(32)).decode()})
        svc.describe.return_value = dict(candidate=False,services=services)
        svc.current.return_value = {k:dict(Id=v[0],State=dict(StartedAt=v[1],Status="running",
            Health=dict(Status="healthy"),Paused=False,Pid=10)) for k,v in services.items()}
        svc.inputs.snapshot.return_value = svc.inputs.before = {}
        def local(path,**kwargs):
            return self.root if str(path) in ("/var/backups","/var/lib") else Path(path)
        with patch.object(history,"trusted",side_effect=local),patch.object(host,"trusted",side_effect=local), \
                patch.object(history,"file_sha",side_effect=lambda p:"host" if str(p)=="/etc/machine-id" else host.file_sha(p)), \
                patch.object(history,"db_identity",return_value=[1]),patch.object(history,"bound_process"), \
                patch.object(history,"verify_kit"):
            review = history.history(svc,"manifest",profile)
            self.assertEqual(review["action"],"repair-history")
            with self.assertRaises(host.Stop):
                history.history(svc,"other",profile,approval=review["approval"])
            self.assertEqual(self.scan(),self.before)
            result = history.history(svc,"manifest",profile,approval=review["approval"])
            self.assertEqual(result["repaired"],7)
            self.assertFalse(history.pending(self.conn))
            self.assertIsNone(history.history(svc,"manifest",profile,optional=True))
            folder = Path(result["directory"])
            record = host.decode((folder/"receipt.json").read_bytes())
            self.assertEqual(record["archive"],host.file_sha(folder/"before.enc"))
            self.assertNotIn(b"private failure",(folder/"before.enc").read_bytes())
            self.assertEqual(record["before"],self.before)
            self.assertEqual(host.decode((folder/"verified.json").read_bytes()),result)
            self.assertFalse(result["serviceSwitch"])
            svc.stop.assert_not_called()
            svc.activate.assert_not_called()


if __name__ == "__main__":
    unittest.main()

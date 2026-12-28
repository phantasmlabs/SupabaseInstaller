package store
import("testing";"supabase-manager/internal/contracts")
// Small legacy catalog fixture for the unchanged provider migration test.
func readyDCS(t *testing.T,s *Store)(contracts.HADCS, contracts.HATrust, contracts.HAWorkspace){
 t.Helper()
 if _,err:=s.db.Exec(`INSERT INTO ha_reservations(id,plan_json,report_json,created_at_ns,expires_at_ns) VALUES('00000000000000000000000000000001','{}','{}',1798461111166213000,1798462011166213000);
INSERT INTO ha_stages(id,reservation_id,state,created_at_ns,updated_at_ns,expires_at_ns,members_json,reservation_json,fresh_report_json) VALUES('000000000000000000000000000003e9','00000000000000000000000000000001','discarded',1798461111167697000,1798461111171368000,1798462011166213000,'[{}, {}, {}]','{}','{}');
INSERT INTO ha_allocations(id,stage_id,active_reservation_id,state,created_at_ns,snapshot_json) VALUES('00000000000000000000000000000001','000000000000000000000000000003e9','00000000000000000000000000000001','allocated',1798461111169814000,'{}');
INSERT INTO ha_servers(id,active_id,slug,http_host,state,created_at_ns,manifest_json,envelope_version,nonce,ciphertext) VALUES('00000000000000000000000000000001','00000000000000000000000000000001','managed','api.example.com','prepared',1798461111171520000,'{}',1,X'E1E33E6DA56AE2E1B15182CB',X'666978747572652D7365616C65642D63726564656E7469616C');
`);err!=nil{t.Fatal(err)}
 return contracts.HADCS{ServerID:"00000000000000000000000000000001"},contracts.HATrust{},contracts.HAWorkspace{}
}

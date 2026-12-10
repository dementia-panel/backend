package nodes_test

import (
	"dementia/backend/internal/store"
	"dementia/backend/internal/testdb"
	"dementia/backend/internal/vpn"
	"testing"
	"time"
)

func TestRetryDoesNotAcceptStaleInstaller(t *testing.T) {
	pool := testdb.Pool(t, store.Migrate)
	vault, err := vpn.NewVault(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	repo := store.New(pool, vault)
	ctx := t.Context()
	const requestID = "repository-test"
	node, err := repo.ReserveNode(ctx, requestID, "First", "203.0.113.9", "first-token", 22, 51820)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.FinishInstall(ctx, requestID, node.ID, "first-token", "", "", "failed"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE nodes SET connection_lost_at=now()-interval '10 minutes',connection_alerted=true WHERE id=$1", node.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ReserveNode(ctx, requestID, "Retry", "203.0.113.9", "second-token", 22, 51820); err != nil {
		t.Fatal(err)
	}
	var reset bool
	if err := pool.QueryRow(ctx, "SELECT connection_lost_at IS NULL AND NOT connection_alerted FROM nodes WHERE id=$1", node.ID).Scan(&reset); err != nil || !reset {
		t.Fatalf("node retry retained previous outage: %v", err)
	}
	if err := repo.TrustNodeHostKey(ctx, requestID, node.ID, "first-token", "old-fingerprint"); err == nil {
		t.Fatal("stale installer changed host key")
	}
	if err := repo.TrustNodeHostKey(ctx, requestID, node.ID, "second-token", "current-fingerprint"); err != nil {
		t.Fatal(err)
	}
}

func TestNodeUpgradePreservesCredentials(t *testing.T) {
	pool := testdb.Pool(t, store.Migrate)
	vault, _ := vpn.NewVault(make([]byte, 32))
	repo := store.New(pool, vault)
	ctx := t.Context()
	const requestID = "node-upgrade-test"
	node, err := repo.ReserveNode(ctx, requestID, "Upgrade", "203.0.113.12", "agent-token", 22, 1234)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.TrustNodeHostKey(ctx, requestID, node.ID, "agent-token", "trusted-key"); err != nil {
		t.Fatal(err)
	}
	private, public, _ := vpn.KeyPair()
	if err := repo.FinishInstall(ctx, requestID, node.ID, "agent-token", public, private, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.BeginNodeUpgrade(ctx, requestID, node.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.VerifyUpgradeHostKey(ctx, requestID, node.ID, "wrong-key"); err == nil {
		t.Fatal("upgrade accepted an untrusted SSH host")
	}
	if err := repo.VerifyUpgradeHostKey(ctx, requestID, node.ID, "trusted-key"); err != nil {
		t.Fatal(err)
	}
	if err := repo.FinishNodeUpgrade(ctx, requestID, node.ID, ""); err != nil {
		t.Fatal(err)
	}
	var storedPublic string
	var storedHeader []byte
	if err := pool.QueryRow(ctx, "SELECT public_key,header_key FROM nodes WHERE id=$1", node.ID).Scan(&storedPublic, &storedHeader); err != nil {
		t.Fatal(err)
	}
	header, err := vault.Open(storedHeader)
	if err != nil || storedPublic != public || header != private {
		t.Fatal("node upgrade changed VPN credentials")
	}
}

func TestNodeConnectionChangeRotatesClientKeys(t *testing.T) {
	pool := testdb.Pool(t, store.Migrate)
	vault, _ := vpn.NewVault(make([]byte, 32))
	repo := store.New(pool, vault)
	ctx := t.Context()
	const requestID = "node-connection-test"
	node, err := repo.ReserveNode(ctx, requestID, "Moved", "203.0.113.12", "agent-token", 22, 1234)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.TrustNodeHostKey(ctx, requestID, node.ID, "agent-token", "trusted-key"); err != nil {
		t.Fatal(err)
	}
	header, public, _ := vpn.KeyPair()
	if err := repo.FinishInstall(ctx, requestID, node.ID, "agent-token", public, header, ""); err != nil {
		t.Fatal(err)
	}
	user, err := repo.CreateUser(ctx, requestID, "endpoint-user", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := repo.CreateSubscription(ctx, requestID, user.ID, "Access", store.NewToken(), time.Now().Add(time.Hour), []string{node.ID})
	if err != nil {
		t.Fatal(err)
	}
	before, err := repo.ProfileForSubscription(ctx, requestID, sub.ID, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE peers SET last_handshake_at=now(),current_handshake_at=now() WHERE node_id=$1`, node.ID); err != nil {
		t.Fatal(err)
	}
	oldIP := "203.0.113.12"
	oldPort := 1234
	if _, err := repo.SetNodeEndpoint(ctx, requestID, node.ID, &oldIP, &oldPort); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.BeginNodeConnectionChange(ctx, requestID, node.ID, "203.0.113.13"); err != nil {
		t.Fatal(err)
	}
	if err := repo.VerifyConnectionChangeHostKey(ctx, requestID, node.ID, "wrong-key"); err == nil {
		t.Fatal("connection change accepted an untrusted host")
	}
	if _, err := repo.BeginNodeConnectionChange(ctx, requestID, node.ID, "203.0.113.13"); err == nil {
		t.Fatal("concurrent connection change was accepted")
	}
	if err := repo.VerifyConnectionChangeHostKey(ctx, requestID, node.ID, "trusted-key"); err != nil {
		t.Fatal(err)
	}
	if err := repo.FinishNodeConnectionChange(ctx, requestID, node.ID, "203.0.113.13", 2222, 51820, ""); err != nil {
		t.Fatal(err)
	}
	got, err := repo.Node(ctx, requestID, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.IP != "203.0.113.13" || got.SSHPort != 2222 || got.VPNPort != 51820 || got.EndpointHost != nil || got.EndpointPort != nil {
		t.Fatalf("wrong address after change: %+v", got)
	}
	after, err := repo.ProfileForSubscription(ctx, requestID, sub.ID, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if before.PrivateKey == after.PrivateKey || before.PublicKey != after.PublicKey || before.HeaderKey != after.HeaderKey || before.Address != after.Address || after.IP != "203.0.113.13" || after.Port != 51820 {
		t.Fatal("client key was not rotated or new endpoint was not applied")
	}
	var used bool
	if err := pool.QueryRow(ctx, `SELECT last_handshake_at IS NOT NULL FROM peers WHERE node_id=$1`, node.ID).Scan(&used); err != nil || used {
		t.Fatalf("changed endpoint retained used-key state: %v", err)
	}
	var retainedHistory bool
	if err := pool.QueryRow(ctx, `SELECT removed_peer_last_handshake_at IS NOT NULL FROM subscriptions WHERE id=$1`, sub.ID).Scan(&retainedHistory); err != nil || !retainedHistory {
		t.Fatalf("connection history was lost: %v", err)
	}
	if got.Revision <= node.Revision {
		t.Fatal("node revision was not advanced to remove the old client key")
	}
	var storedPublic string
	var storedHeader, storedToken []byte
	if err := pool.QueryRow(ctx, "SELECT public_key,header_key,agent_token_hash FROM nodes WHERE id=$1", node.ID).Scan(&storedPublic, &storedHeader, &storedToken); err != nil {
		t.Fatal(err)
	}
	gotHeader, err := vault.Open(storedHeader)
	if err != nil || storedPublic != public || gotHeader != header || string(storedToken) != string(store.HashToken("agent-token")) {
		t.Fatal("connection change altered node keys or agent token")
	}
	if _, err := repo.BeginNodeConnectionChange(ctx, requestID, node.ID, "203.0.113.13"); err != nil {
		t.Fatal(err)
	}
	if err := repo.FinishNodeConnectionChange(ctx, requestID, node.ID, "203.0.113.13", 2200, 51820, ""); err != nil {
		t.Fatal(err)
	}
	sshOnly, err := repo.ProfileForSubscription(ctx, requestID, sub.ID, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sshOnly.PrivateKey != after.PrivateKey {
		t.Fatal("changing only the SSH port rotated the client key")
	}
}

func TestNodeEndpointChangeReissuesKeysForEveryDevice(t *testing.T) {
	pool := testdb.Pool(t, store.Migrate)
	vault, err := vpn.NewVault(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	repo := store.New(pool, vault)
	ctx := t.Context()
	const requestID = "endpoint-device-test"
	node, err := repo.ReserveNode(ctx, requestID, "Changed endpoint", "203.0.113.31", "agent-token", 22, 51820)
	if err != nil {
		t.Fatal(err)
	}
	header, public, err := vpn.KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.FinishInstall(ctx, requestID, node.ID, "agent-token", public, header, ""); err != nil {
		t.Fatal(err)
	}
	user, err := repo.CreateUser(ctx, requestID, "two-devices", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	token := store.NewToken()
	sub, err := repo.CreateSubscription(ctx, requestID, user.ID, "Access", token, time.Now().Add(time.Hour), []string{node.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateDevice(ctx, requestID, user.ID, "Phone"); err != nil {
		t.Fatal(err)
	}
	devices, err := repo.PublicDevices(ctx, requestID, sub.ID, token)
	if err != nil || len(devices) != 2 {
		t.Fatalf("expected two devices: %v, %d", err, len(devices))
	}
	oldKeys := make(map[string]string)
	for _, device := range devices {
		profile, err := repo.ProfileForSubscription(ctx, requestID, sub.ID, node.ID, device.ID)
		if err != nil {
			t.Fatal(err)
		}
		oldKeys[device.ID] = profile.PrivateKey
	}
	previousState, err := repo.State(ctx, requestID, node.ID, "agent-token")
	if err != nil || len(previousState.Peers) != 2 {
		t.Fatalf("expected two original agent peers: %v, %d", err, len(previousState.Peers))
	}
	oldPublic := make(map[string]bool)
	for _, peer := range previousState.Peers {
		oldPublic[peer.PublicKey] = true
	}
	if _, err := pool.Exec(ctx, `UPDATE peers SET last_handshake_at=now(),current_handshake_at=now() WHERE node_id=$1`, node.ID); err != nil {
		t.Fatal(err)
	}
	host := "vpn.example.test"
	port := 51821
	changed, err := repo.SetNodeEndpoint(ctx, requestID, node.ID, &host, &port)
	if err != nil || changed.Revision <= node.Revision {
		t.Fatalf("endpoint change did not request node sync: %v", err)
	}
	servers, err := repo.PublicDeviceServers(ctx, requestID, sub.ID, token)
	if err != nil || len(servers) != 2 {
		t.Fatalf("expected two device-server entries: %v, %d", err, len(servers))
	}
	for _, server := range servers {
		if server.LastConnectedAt != nil {
			t.Fatalf("replacement key remains used for device %s", server.DeviceID)
		}
		profile, err := repo.ProfileForSubscription(ctx, requestID, sub.ID, node.ID, server.DeviceID)
		if err != nil {
			t.Fatal(err)
		}
		if profile.PrivateKey == oldKeys[server.DeviceID] || profile.IP != host || profile.Port != port {
			t.Fatalf("replacement profile is stale for device %s", server.DeviceID)
		}
		oldKeys[server.DeviceID] = profile.PrivateKey
	}
	newState, err := repo.State(ctx, requestID, node.ID, "agent-token")
	if err != nil || len(newState.Peers) != 2 || newState.Revision <= previousState.Revision {
		t.Fatalf("node did not receive replacement peers: %v, %d", err, len(newState.Peers))
	}
	for _, peer := range newState.Peers {
		if oldPublic[peer.PublicKey] {
			t.Fatal("old client key remains in the node configuration")
		}
	}
	unchanged, err := repo.SetNodeEndpoint(ctx, requestID, node.ID, &host, &port)
	if err != nil || unchanged.Revision != changed.Revision {
		t.Fatalf("saving the same endpoint changed the revision: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE peers SET last_handshake_at=now() WHERE node_id=$1`, node.ID); err != nil {
		t.Fatal(err)
	}
	forced, err := repo.SetNodeEndpoint(ctx, requestID, node.ID, &host, &port, true)
	if err != nil || forced.Revision <= unchanged.Revision {
		t.Fatalf("forced reissue did not request node sync: %v", err)
	}
	for _, device := range devices {
		profile, err := repo.ProfileForSubscription(ctx, requestID, sub.ID, node.ID, device.ID)
		if err != nil || profile.PrivateKey == oldKeys[device.ID] {
			t.Fatalf("forced reissue did not replace key for device %s: %v", device.ID, err)
		}
	}
	servers, err = repo.PublicDeviceServers(ctx, requestID, sub.ID, token)
	if err != nil || len(servers) != 2 {
		t.Fatalf("expected two reissued device-server entries: %v, %d", err, len(servers))
	}
	for _, server := range servers {
		if server.LastConnectedAt != nil {
			t.Fatalf("forced reissue retained used-key state for device %s", server.DeviceID)
		}
	}
}

func TestNodeOnlineUserCounts(t *testing.T) {
	pool := testdb.Pool(t, store.Migrate)
	vault, _ := vpn.NewVault(make([]byte, 32))
	repo := store.New(pool, vault)
	ctx := t.Context()
	const requestID = "node-devices-test"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var nodes []store.Node
	for _, ip := range []string{"203.0.113.10", "203.0.113.11"} {
		node, err := repo.ReserveNode(ctx, requestID, ip, ip, ip, 22, 51820)
		if err != nil {
			t.Fatal(err)
		}
		private, public, err := vpn.KeyPair()
		if err != nil {
			t.Fatal(err)
		}
		if err = repo.FinishInstall(ctx, requestID, node.ID, ip, public, private, ""); err != nil {
			t.Fatal(err)
		}
		nodes = append(nodes, node)
	}
	user, err := repo.CreateUser(ctx, requestID, "alice", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"First access", "Second access"} {
		if _, err = repo.CreateSubscription(ctx, requestID, user.ID, name, store.NewToken(), time.Now().Add(time.Hour), []string{nodes[0].ID, nodes[1].ID}); err != nil {
			t.Fatal(err)
		}
	}
	device, err := repo.CreateDevice(ctx, requestID, user.ID, "Phone")
	if err != nil {
		t.Fatal(err)
	}
	reset := func() {
		exec("UPDATE users SET enabled=true")
		exec("UPDATE subscriptions SET enabled=true,expires_at=now()+interval '1 hour',traffic_limit_bytes=NULL,traffic_used_bytes=0")
		exec("UPDATE peers SET current_handshake_at=now()")
		exec("UPDATE nodes SET enabled=true,status='ready',applied_revision=revision,handshakes_reported_at=now(),last_seen_at=now()")
	}
	check := func(first, second int) {
		t.Helper()
		all, err := repo.Nodes(ctx, requestID)
		if err != nil || len(all) != 2 {
			t.Fatalf("list nodes: %v", err)
		}
		expected := map[string]int{nodes[0].ID: first, nodes[1].ID: second}
		for _, node := range all {
			if node.OnlineUserCount != expected[node.ID] {
				t.Fatalf("node %s: %d users, want %d", node.ID, node.OnlineUserCount, expected[node.ID])
			}
			detail, err := repo.Node(ctx, requestID, node.ID)
			if err != nil || detail.OnlineUserCount != expected[node.ID] {
				t.Fatalf("node detail: %+v, %v", detail, err)
			}
		}
	}
	reset()
	check(1, 1)
	exec("UPDATE peers SET current_handshake_at=now()-interval '4 minutes' WHERE node_id=$1 AND device_id=$2", nodes[0].ID, device.ID)
	check(1, 1)
	for _, sql := range []string{
		"UPDATE nodes SET handshakes_reported_at=now()-interval '2 minutes' WHERE id=$1",
		"UPDATE nodes SET applied_revision=revision-1 WHERE id=$1",
		"UPDATE nodes SET enabled=false WHERE id=$1",
		"UPDATE nodes SET status='failed' WHERE id=$1",
	} {
		reset()
		exec(sql, nodes[0].ID)
		check(0, 1)
	}
	for _, sql := range []string{
		"UPDATE users SET enabled=false",
		"UPDATE subscriptions SET enabled=false",
		"UPDATE subscriptions SET expires_at=now()-interval '1 minute'",
		"UPDATE subscriptions SET traffic_limit_bytes=1,traffic_used_bytes=1",
	} {
		reset()
		exec(sql)
		check(0, 0)
	}
	reset()
	name := "Renamed"
	renamed, err := repo.UpdateNode(ctx, requestID, nodes[0].ID, &name, nil)
	if err != nil || renamed.OnlineUserCount != 1 {
		t.Fatalf("update returning: %+v %v", renamed, err)
	}
	if err := repo.DeleteDevice(ctx, requestID, user.ID, device.ID); err != nil {
		t.Fatal(err)
	}
	exec("UPDATE nodes SET applied_revision=revision,handshakes_reported_at=now()")
	check(1, 1)
	metrics, err := repo.NodeMetrics(ctx, requestID)
	if err != nil || metrics.OnlineUsers != 1 || metrics.PeakOnlineUsers != 1 {
		t.Fatalf("current unique users: %+v, %v", metrics, err)
	}
	exec(`INSERT INTO traffic_daily(day,node_id,user_id,received_bytes,sent_bytes)
		VALUES ((now() AT TIME ZONE 'UTC')::date,$1,$3,100,25),
		       ((now() AT TIME ZONE 'UTC')::date,$2,$3,200,50)`, nodes[0].ID, nodes[1].ID, user.ID)
	if err := repo.SampleOnlinePeak(ctx, requestID); err != nil {
		t.Fatal(err)
	}
	exec("UPDATE peers SET current_handshake_at=now()-interval '4 minutes'")
	metrics, err = repo.NodeMetrics(ctx, requestID)
	if err != nil || metrics.OnlineUsers != 0 || metrics.PeakOnlineUsers != 1 || metrics.TrafficTodayBytes != 375 {
		t.Fatalf("persisted peak and daily traffic: %+v, %v", metrics, err)
	}
}

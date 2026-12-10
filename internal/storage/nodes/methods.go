package nodes

import (
	"context"
	"dementia/backend/internal/lib/logger/with"
	. "dementia/backend/internal/storage/shared"
	"dementia/backend/internal/vpn"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
)

func (s Repository) ReserveNode(ctx context.Context, requestID string, name, ip, token string, sshPort, vpnPort int, resetHostKey ...bool) (Node, error) {
	const op = "internal/storage/nodes/ReserveNode"
	log := with.WithOpAndRequestID(slog.Default(), op, requestID)
	log.Debug("repository operation")
	return ScanNode(s.DB.QueryRow(ctx, `INSERT INTO nodes(name,ip,host_key,agent_token_hash,ssh_port,vpn_port,operation_stage)
		VALUES($1,$2,'',$3,$4,$5,'queued') ON CONFLICT(ip) DO UPDATE
		SET name=EXCLUDED.name, agent_token_hash=EXCLUDED.agent_token_hash, status='installing',error=NULL,operation_stage='queued',
		    retired_at=NULL,enabled=true,ssh_port=EXCLUDED.ssh_port,vpn_port=EXCLUDED.vpn_port,
		    host_key=CASE WHEN nodes.operation_stage='removed' OR $6 THEN '' ELSE nodes.host_key END,
		    endpoint_host=CASE WHEN nodes.retired_at IS NOT NULL THEN NULL ELSE nodes.endpoint_host END,
		    endpoint_port=CASE WHEN nodes.retired_at IS NOT NULL THEN NULL ELSE nodes.endpoint_port END,
		    last_seen_at=NULL,handshakes_reported_at=NULL,connection_ok=NULL,connection_checked_at=NULL,applied_revision=0,revision=nodes.revision+1,agent_version=''
		WHERE nodes.operation_stage<>'removing' AND
		    (nodes.retired_at IS NOT NULL OR (nodes.status='failed'
		     AND nodes.vpn_port=EXCLUDED.vpn_port AND nodes.ssh_port=EXCLUDED.ssh_port))
		RETURNING `+NodeProvisionColumns, name, ip, HashToken(token), sshPort, vpnPort, len(resetHostKey) > 0 && resetHostKey[0]))
}
func (s Repository) TrustNodeHostKey(ctx context.Context, requestID string, id, token, fingerprint string) error {
	const op = "internal/storage/nodes/TrustNodeHostKey"
	log := with.WithOpAndRequestID(slog.Default(), op, requestID)
	log.Debug("repository operation")
	tag, err := s.DB.Exec(ctx, `UPDATE nodes SET host_key=$3
        WHERE id=$1 AND agent_token_hash=$2 AND status='installing' AND retired_at IS NULL
          AND (host_key='' OR host_key=$3)`, id, HashToken(token), fingerprint)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("SSH server key changed or installation is no longer active")
	}
	return nil
}
func (s Repository) Node(ctx context.Context, requestID string, id string) (Node, error) {
	const op = "internal/storage/nodes/Node"
	log := with.WithOpAndRequestID(slog.Default(), op, requestID)
	log.Debug("repository operation")
	return ScanNode(s.DB.QueryRow(ctx, "SELECT "+NodeColumns+" FROM nodes WHERE id=$1", id))
}
func (s Repository) Nodes(ctx context.Context, requestID string) ([]Node, error) {
	const op = "internal/storage/nodes/Nodes"
	log := with.WithOpAndRequestID(slog.Default(), op, requestID)
	log.Debug("repository operation")
	rows, err := s.DB.Query(ctx, "SELECT "+NodeColumns+" FROM nodes WHERE retired_at IS NULL ORDER BY created_at,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Node{}
	for rows.Next() {
		n, err := ScanNode(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, n)
	}
	return result, rows.Err()
}
func (s Repository) FinishInstall(ctx context.Context, requestID string, id, token, publicKey, headerKey, failure string) error {
	const op = "internal/storage/nodes/FinishInstall"
	log := with.WithOpAndRequestID(slog.Default(), op, requestID)
	log.Debug("repository operation")
	if failure != "" {
		_, err := s.DB.Exec(ctx, `UPDATE nodes SET status='failed',error=$3 WHERE id=$1 AND agent_token_hash=$2 AND status='installing'`, id, HashToken(token), failure)
		return err
	}
	_, err := s.DB.Exec(ctx, `UPDATE nodes SET status='ready',operation_stage='complete',public_key=$3,header_key=$4,error=NULL
		WHERE id=$1 AND agent_token_hash=$2 AND status='installing'`, id, HashToken(token), publicKey, s.Vault.Seal(headerKey))
	return err
}
func (s Repository) RecoverInstallations(ctx context.Context, requestID string) error {
	const op = "internal/storage/nodes/RecoverInstallations"
	log := with.WithOpAndRequestID(slog.Default(), op, requestID)
	log.Debug("repository operation")
	_, err := s.DB.Exec(ctx, `UPDATE nodes SET status=CASE WHEN status='installing' THEN 'failed' ELSE status END,
 error=CASE WHEN operation_stage='removing' THEN 'remote cleanup interrupted; retry removal'
            WHEN operation_stage='upgrading' THEN 'node update interrupted; retry update'
            WHEN operation_stage='reconfiguring' THEN 'node connection change interrupted; verify the VPN port on the VPS and retry'
            ELSE 'installation interrupted; submit credentials again' END,
 operation_stage=CASE WHEN operation_stage='removing' THEN 'remove_failed'
                      WHEN operation_stage='upgrading' THEN 'upgrade_failed'
                      WHEN operation_stage='reconfiguring' THEN 'reconfigure_failed' ELSE operation_stage END
 WHERE status='installing' OR operation_stage IN ('removing','upgrading','reconfiguring')`)
	return err
}

func (s Repository) BeginNodeUpgrade(ctx context.Context, requestID, id string) (Node, error) {
	return ScanNode(s.DB.QueryRow(ctx, `UPDATE nodes SET operation_stage='upgrading',error=NULL
        WHERE id=$1 AND status='ready' AND retired_at IS NULL
          AND operation_stage NOT IN ('upgrading','removing','reconfiguring') RETURNING `+NodeColumns, id))
}

func (s Repository) VerifyUpgradeHostKey(ctx context.Context, requestID, id, key string) error {
	var trusted bool
	err := s.DB.QueryRow(ctx, `SELECT host_key<>'' AND host_key=$2 FROM nodes
        WHERE id=$1 AND operation_stage='upgrading'`, id, key).Scan(&trusted)
	if err != nil {
		return err
	}
	if !trusted {
		return ErrNodeUnavailable
	}
	return nil
}

func (s Repository) FinishNodeUpgrade(ctx context.Context, requestID, id, failure string) error {
	stage := "complete"
	if failure != "" {
		stage = "upgrade_failed"
	}
	_, err := s.DB.Exec(ctx, `UPDATE nodes SET operation_stage=$2,error=nullif($3,'')
        WHERE id=$1 AND operation_stage='upgrading'`, id, stage, failure)
	return err
}

func (s Repository) BeginNodeConnectionChange(ctx context.Context, requestID, id, ip string) (Node, error) {
	return ScanNode(s.DB.QueryRow(ctx, `UPDATE nodes SET operation_stage='reconfiguring',error=NULL
		WHERE id=$1 AND status='ready' AND retired_at IS NULL
		AND operation_stage NOT IN ('reconfiguring','upgrading','removing')
		AND NOT EXISTS (SELECT 1 FROM nodes other WHERE other.ip=$2::inet AND other.id<>$1)
		RETURNING `+NodeColumns, id, ip))
}

func (s Repository) VerifyConnectionChangeHostKey(ctx context.Context, requestID, id, key string) error {
	var trusted bool
	err := s.DB.QueryRow(ctx, `SELECT host_key<>'' AND host_key=$2 FROM nodes
		WHERE id=$1 AND operation_stage='reconfiguring'`, id, key).Scan(&trusted)
	if err != nil {
		return err
	}
	if !trusted {
		return ErrNodeUnavailable
	}
	return nil
}

func (s Repository) FinishNodeConnectionChange(ctx context.Context, requestID, id, ip string, sshPort, vpnPort int, failure string) error {
	if failure != "" {
		_, err := s.DB.Exec(ctx, `UPDATE nodes SET operation_stage='reconfigure_failed',error=$2
			WHERE id=$1 AND operation_stage='reconfiguring'`, id, failure)
		return err
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var previousIP string
		var previousPort int
		if err := tx.QueryRow(ctx, `SELECT host(ip),vpn_port FROM nodes WHERE id=$1 AND operation_stage='reconfiguring' FOR UPDATE`, id).Scan(&previousIP, &previousPort); err != nil {
			return err
		}
		changed := previousIP != ip || previousPort != vpnPort
		if changed {
			if _, err := tx.Exec(ctx, `UPDATE subscriptions s SET removed_peer_last_handshake_at=greatest(s.removed_peer_last_handshake_at,history.connected_at)
				FROM (SELECT subscription_id,max(last_handshake_at) AS connected_at FROM peers WHERE node_id=$1 GROUP BY subscription_id) history
				WHERE s.id=history.subscription_id AND history.connected_at IS NOT NULL`, id); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `SELECT public_key FROM peers WHERE node_id=$1 ORDER BY subscription_id,device_id FOR UPDATE`, id)
			if err != nil {
				return err
			}
			keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			for _, oldPublic := range keys {
				private, public, err := vpn.KeyPair()
				if err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE peers SET private_key=$3,public_key=$4,
					last_handshake_at=NULL,current_handshake_at=NULL,received_counter=0,sent_counter=0
					WHERE node_id=$1 AND public_key=$2`, id, oldPublic, s.Vault.Seal(private), public); err != nil {
					return err
				}
			}
		}
		_, err := tx.Exec(ctx, `UPDATE nodes SET
			endpoint_host=CASE WHEN endpoint_host=host(ip) THEN NULL ELSE endpoint_host END,
			endpoint_port=CASE WHEN endpoint_port=vpn_port THEN NULL ELSE endpoint_port END,
			ip=$2,ssh_port=$3,vpn_port=$4,operation_stage='complete',error=NULL,
			connection_ok=NULL,connection_checked_at=NULL,
			revision=revision+CASE WHEN $5 THEN 1 ELSE 0 END
			WHERE id=$1 AND operation_stage='reconfiguring'`, id, ip, sshPort, vpnPort, changed)
		return err
	})
}
func (s Repository) UpdateNode(ctx context.Context, requestID string, id string, name *string, enabled *bool) (Node, error) {
	const op = "internal/storage/nodes/UpdateNode"
	log := with.WithOpAndRequestID(slog.Default(), op, requestID)
	log.Debug("repository operation")
	return ScanNode(s.DB.QueryRow(ctx, `UPDATE nodes SET name=coalesce($2,name),enabled=coalesce($3,enabled),
	    revision=revision+CASE WHEN enabled IS DISTINCT FROM coalesce($3,enabled) THEN 1 ELSE 0 END
	    WHERE id=$1 AND retired_at IS NULL RETURNING `+NodeColumns, id, name, enabled))
}
func (s Repository) RestartNode(ctx context.Context, requestID string, id string) (Node, error) {
	const op = "internal/storage/nodes/RestartNode"
	log := with.WithOpAndRequestID(slog.Default(), op, requestID)
	log.Debug("repository operation")
	return ScanNode(s.DB.QueryRow(ctx, `UPDATE nodes SET restart_revision=restart_revision+1
	    WHERE id=$1 AND status='ready' AND retired_at IS NULL RETURNING `+NodeColumns, id))
}

package shared

import (
	"context"
	"dementia/backend/internal/vpn"

	"github.com/jackc/pgx/v5"
)

func (s *Connection) RotateNodeClientKeys(ctx context.Context, tx pgx.Tx, nodeID string) error {
	if _, err := tx.Exec(ctx, `UPDATE subscriptions s SET removed_peer_last_handshake_at=greatest(s.removed_peer_last_handshake_at,history.connected_at)
		FROM (SELECT subscription_id,max(last_handshake_at) AS connected_at FROM peers WHERE node_id=$1 GROUP BY subscription_id) history
		WHERE s.id=history.subscription_id AND history.connected_at IS NOT NULL`, nodeID); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT public_key FROM peers WHERE node_id=$1 ORDER BY subscription_id,device_id FOR UPDATE`, nodeID)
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
			WHERE node_id=$1 AND public_key=$2`, nodeID, oldPublic, s.Vault.Seal(private), public); err != nil {
			return err
		}
	}
	return nil
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"time"

	"supabase-manager/apps/provisioner/internal/dbbackup"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapgprimary"
)

func seatSnapshot(args []string, input io.Reader, output io.Writer) error {
	if len(args) != 2 && len(args) != 4 {
		return contracts.ErrBackupInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(input, 65537))
	if err != nil || len(raw) > 65536 {
		return contracts.ErrBackupInvalid
	}
	q, ok := contracts.DecodeHAPurgeRequest(bytes.TrimSuffix(raw, []byte("\n")))
	if !ok || q.Action != "probe" {
		return contracts.ErrBackupInvalid
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
	defer cancel()
	key := os.Getenv("DATABASE_BACKUP_KEY_FILE")
	var receipt dbbackup.SeatReceipt
	switch {
	case args[0] == "backup-ha-seat" && len(args) == 2:
		runner := hapgprimary.Runner{Root: os.Getenv("NODE_PROJECT_ROOT"), SeedImage: os.Getenv("NODE_HA_SEED_IMAGE")}
		receipt, err = dbbackup.BackupSeat(ctx, runner, q, key, args[1])
	case args[0] == "restore-ha-seat" && len(args) == 4:
		if os.Getenv("NODE_PROJECT_ROOT") != "" || os.Getenv("PROJECT_ROOT") != "" || os.Getenv("PROVISIONER_MODE") != "" {
			return contracts.ErrBackupInvalid
		}
		receipt, err = dbbackup.RestoreSeat(ctx, q, key, args[1], args[2], args[3])
	default:
		return contracts.ErrBackupInvalid
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(receipt)
}

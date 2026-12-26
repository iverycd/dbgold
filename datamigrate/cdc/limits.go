package cdc

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"dbgold/datamigrate"
)

// Account for the before/after images, their interface slots, and the change
// record. This is an estimate of buffered data, not a process RSS limit.
func bufferedChangeBytes(changes []Change) int64 {
	var n int64
	for _, ch := range changes {
		n += 64 + 16*int64(len(ch.Before)+len(ch.After)) + datamigrate.EstimateRowBytes(ch.Before) + datamigrate.EstimateRowBytes(ch.After)
	}
	return n
}

func transactionLimit(cfg Config) (int64, error) {
	if cfg.MaxTransactionBytes > 0 {
		return cfg.MaxTransactionBytes, nil
	}
	setting := strings.TrimSpace(os.Getenv("DBGOLD_CDC_MAX_TRANSACTION_BYTES"))
	if setting == "" {
		return 256 << 20, nil
	}
	n, err := strconv.ParseInt(setting, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("DBGOLD_CDC_MAX_TRANSACTION_BYTES 必须为正整数")
	}
	return n, nil
}

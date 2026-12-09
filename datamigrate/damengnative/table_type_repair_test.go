package damengnative

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReplaceTableColumnTypesPreservesNativeDefinition(t *testing.T) {
	sql := `CREATE TABLE "DST"."T" (
    "amount" DECIMAL(16, 2) DEFAULT 1.25 NOT NULL,
    "note" VARCHAR(100) DEFAULT 'amount DECIMAL(16, 2)',
    CONSTRAINT "amount" CHECK ("amount" >= 0)
) PARTITION BY RANGE ("note") (PARTITION "LO" VALUES LESS THAN ('a'))`
	original := map[string]string{"amount": "DECIMAL(16,2)"}
	got, ok, err := ReplaceTableColumnTypes(sql, original, map[string]string{"amount": "DECIMAL(18,4)"})
	require.NoError(t, err)
	require.True(t, ok)
	require.Contains(t, got, `"amount" DECIMAL(18,4) DEFAULT 1.25 NOT NULL`)
	require.Contains(t, got, `DEFAULT 'amount DECIMAL(16, 2)'`)
	require.Contains(t, got, `CONSTRAINT "amount" CHECK ("amount" >= 0)`)
	require.Contains(t, got, `PARTITION BY RANGE ("note")`)
	_, _, err = ReplaceTableColumnTypes(sql, map[string]string{"amount": "DECIMAL"}, map[string]string{"amount": "DECIMAL(18,4)"})
	require.Error(t, err)
}

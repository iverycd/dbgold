package source

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOracleGBase8aSourceIntegration(t *testing.T) {
	dsn, owner := os.Getenv("DBGOLD_ORACLE_GBASE8A_DSN"), os.Getenv("DBGOLD_ORACLE_GBASE8A_SCHEMA")
	if dsn == "" || owner == "" || os.Getenv("DBGOLD_ORACLE_GBASE8A_ALLOW_DDL") != "1" {
		t.Skip("需要独立 Oracle 测试用户和 DBGOLD_ORACLE_GBASE8A_ALLOW_DDL=1")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	raw, err := NewOracleForGBase8aContext(ctx, dsn, owner, ConnPoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	defer raw.Close()
	r := NewOracleGBase8aReader(raw, false)
	_, err = r.CheckGBase8aSource(ctx)
	require.NoError(t, err)
	table := fmt.Sprintf("ORS_%X", time.Now().UnixNano())
	qualified, seq := r.tableName(table), r.tableName(table+"_S")
	exec := func(statement string) {
		_, err := r.db.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}
	drop := func(statement string) {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, err := r.db.ExecContext(cleanup, statement)
		require.NoError(t, err)
	}
	exec("CREATE SEQUENCE " + seq + " START WITH 9007199254740994 NOCACHE")
	defer drop("DROP SEQUENCE " + seq)
	exec("CREATE TABLE " + qualified + ` (
        ID NUMBER(18) NOT NULL PRIMARY KEY, K NUMBER(6) NOT NULL, V NUMBER DEFAULT 0.00012345,
        D DATE, TS TIMESTAMP(6), TZ TIMESTAMP(6) WITH TIME ZONE, C VARCHAR2(10 CHAR) DEFAULT 'O''Brien',
        DOC CLOB, PAYLOAD BLOB, B RAW(16), A NUMBER(28,7), CHECK (K>=0))
        PARTITION BY RANGE(K) (PARTITION P0 VALUES LESS THAN (10),PARTITION P1 VALUES LESS THAN (MAXVALUE))`)
	defer drop("DROP TABLE " + qualified + " PURGE")
	exec("CREATE INDEX " + r.tableName(table+"_I") + " ON " + qualified + " (K)")
	exec("CREATE TRIGGER " + r.tableName(table+"_T") + " BEFORE INSERT ON " + qualified + ` FOR EACH ROW
        BEGIN IF :NEW.ID IS NULL THEN SELECT ` + seq + `.NEXTVAL INTO :NEW.ID FROM DUAL; END IF; END;`)
	exec("COMMENT ON TABLE " + qualified + " IS '中文表'")
	exec("COMMENT ON COLUMN " + qualified + ".C IS '中文注释'")
	exec("INSERT INTO " + qualified + ` (ID,K,V,D,TS,TZ,DOC,PAYLOAD,B,A) VALUES (9007199254740993,5,.125,
    TO_DATE('2025-11-12 18:36:45','YYYY-MM-DD HH24:MI:SS'),TIMESTAMP '2026-01-01 00:00:00.000123',
    TO_TIMESTAMP_TZ('2025-12-31 23:02:03.123456 -08:00','YYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM'),
    EMPTY_CLOB(),EMPTY_BLOB(),HEXTORAW('0001FF'),98765432109876543210.1234567)`)
	exec("INSERT INTO " + qualified + ` (ID,K,DOC,PAYLOAD) VALUES (3,20,TO_CLOB('中文')||CHR(0)||TO_CLOB('abc'),HEXTORAW('1100FF'))`)
	exec("INSERT INTO " + qualified + " (ID,K) VALUES (2,20)")
	exec("INSERT INTO " + qualified + " (ID,K,DOC) VALUES (4,20,RPAD(TO_CLOB('A'),10000,'A'))")
	names, err := r.ListTablesByName(ctx, []string{table})
	require.NoError(t, err)
	require.Equal(t, []string{table}, names)
	names, err = r.ListTables(ctx)
	require.NoError(t, err)
	require.Contains(t, names, table)
	ddl, err := r.GetTableSourceDDL(ctx, table)
	require.NoError(t, err)
	require.Contains(t, ddl, "CHECK")
	require.Contains(t, ddl, table+"_I")
	info, err := r.GBase8aTable(ctx, table)
	require.NoError(t, err)
	require.Equal(t, "中文表", info.Comment)
	require.Equal(t, "中文注释", info.Columns[6].Comment)
	require.Equal(t, "O'Brien", *info.Columns[6].Default)
	require.Equal(t, "auto_increment", info.Columns[0].Extra)
	require.Equal(t, "int", info.Columns[1].DataType)
	require.False(t, info.Columns[1].IsNullable)
	require.True(t, info.Columns[2].IsNullable)
	require.Equal(t, int64(8), info.Columns[2].Scale)
	require.NotNil(t, info.Partition)
	require.Equal(t, "NUMBER", info.Partition.Keys[0].DataType)
	lo, hi, next, err := r.GBase8aAutoValues(ctx, table, "ID", ddl)
	require.NoError(t, err)
	require.Equal(t, []string{"2", "9007199254740993", "9007199254740994"}, []string{lo, hi, next})
	maximum, err := r.GBase8aAutoRow(ctx, table, "ID", hi, info.Columns[:2])
	require.NoError(t, err)
	require.Equal(t, []any{hi, "5"}, maximum)
	indexes, err := r.PartitionIndexes(ctx, table)
	require.NoError(t, err)
	require.Len(t, indexes, 2)
	keys, err := r.GBase8aForeignKeys(ctx, table)
	require.NoError(t, err)
	require.Empty(t, keys)
	checks, err := r.PartitionHasChecks(ctx, table)
	require.NoError(t, err)
	require.True(t, checks)
	counts, err := r.GBase8aLeafCounts(ctx, table, info.Partition)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{strings.ToUpper(owner) + ".P0": 1, strings.ToUpper(owner) + ".P1": 3}, counts)
	got := map[string][]any{}
	for _, leaf := range []string{"P0", "P1"} {
		err := r.StreamGBase8aRows(ctx, table, leaf, info.Columns, 1, func(batch [][]any) error {
			got[batch[0][0].(string)] = batch[0]
			return nil
		})
		require.NoError(t, err)
	}
	require.Equal(t, []any{hi, "5", "0.125", "2025-11-12 18:36:45", "2026-01-01 00:00:00.000123", "2026-01-01 07:02:03.123456", "O'Brien", "", []byte{}, []byte{0, 1, 255}, "98765432109876543210.1234567"}, got[hi])
	require.Equal(t, "中文\x00abc", got["3"][7])
	require.Equal(t, []byte{17, 0, 255}, got["3"][8])
	require.Nil(t, got["2"][7])
	require.Nil(t, got["2"][8])
	require.Equal(t, strings.Repeat("A", 10000), got["4"][7])

	// An unrelated table using this sequence must prevent per-table
	// allocation, even if it is not selected for migration.
	child := table + "_C"
	other := r.tableName(child)
	exec("CREATE TABLE " + other + " (ID NUMBER(18) NOT NULL, PARENT_ID NUMBER(18) REFERENCES " + qualified + "(ID))")
	defer drop("DROP TABLE " + other + " PURGE")
	exec("CREATE TRIGGER " + r.tableName(table+"_CT") + " BEFORE INSERT ON " + other + " FOR EACH ROW BEGIN :NEW.ID := " + seq + ".NEXTVAL; END;")
	_, _, _, err = r.GBase8aAutoValues(ctx, table, "ID", ddl)
	require.ErrorContains(t, err, "共享")
	keys, err = r.GBase8aForeignKeys(ctx, child)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	require.Equal(t, table, keys[0].RefTable)
	require.Equal(t, []string{"PARENT_ID"}, keys[0].Columns)
	require.Equal(t, []string{"ID"}, keys[0].RefColumns)
	checks, err = r.PartitionHasChecks(ctx, child)
	require.NoError(t, err)
	require.False(t, checks)
	exec("ALTER SEQUENCE " + seq + " CACHE 20")
	_, _, _, err = r.GBase8aAutoValues(ctx, table, "ID", ddl)
	require.ErrorContains(t, err, "缓存")

	// A quoted mixed-case table and column with an unqualified sequence
	// reference must resolve against the trigger owner, not an uppercased
	// version of the table or a guessed sequence name.
	mixed, second := table+"_Mixed", table+"_S2"
	ordinary := r.tableName(mixed)
	exec("CREATE SEQUENCE " + r.tableName(second) + " START WITH 7 NOCACHE")
	defer drop("DROP SEQUENCE " + r.tableName(second))
	exec("CREATE TABLE " + ordinary + ` ("OrderId" NUMBER(9) PRIMARY KEY, "Payload" NVARCHAR2(40))`)
	defer drop("DROP TABLE " + ordinary + " PURGE")
	exec("CREATE TRIGGER " + r.tableName(table+"_M") + " BEFORE INSERT ON " + ordinary +
		` FOR EACH ROW WHEN (NEW."OrderId" IS NULL) BEGIN :NEW."OrderId" := ` + second + ".NEXTVAL; END;")
	exec("INSERT INTO " + ordinary + ` ("OrderId","Payload") VALUES (6,N'Ab中文')`)
	names, err = r.ListTablesByName(ctx, []string{mixed, strings.ToUpper(mixed)})
	require.NoError(t, err)
	require.Equal(t, []string{mixed}, names)
	mixedInfo, err := r.GBase8aTable(ctx, mixed)
	require.NoError(t, err)
	require.Nil(t, mixedInfo.Partition)
	require.Equal(t, "OrderId", mixedInfo.Columns[0].Name)
	require.Equal(t, "auto_increment", mixedInfo.Columns[0].Extra)
	lo, hi, next, err = r.GBase8aAutoValues(ctx, mixed, "OrderId", "")
	require.NoError(t, err)
	require.Equal(t, []string{"6", "6", "7"}, []string{lo, hi, next})
	counts, err = r.GBase8aLeafCounts(ctx, mixed, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"": 1}, counts)
	err = r.StreamGBase8aRows(ctx, mixed, "", mixedInfo.Columns, 10, func(rows [][]any) error {
		require.Equal(t, [][]any{{"6", "Ab中文"}}, rows)
		return nil
	})
	require.NoError(t, err)
	exec("INSERT INTO " + ordinary + ` ("Payload") VALUES (N'next')`)
	var actualID int
	require.NoError(t, r.db.QueryRowContext(ctx, `SELECT "OrderId" FROM `+ordinary+` WHERE "Payload"=N'next'`).Scan(&actualID))
	require.Equal(t, 7, actualID)
}

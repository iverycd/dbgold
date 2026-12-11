package source

import (
	"context"
	"database/sql"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Set MYSQL_XUGU_TEST_SOURCE_DSN to exercise migration reads on a test database.
func TestMySQLXuguSourceIntegration(t *testing.T) {
	dsn := os.Getenv("MYSQL_XUGU_TEST_SOURCE_DSN")
	if dsn == "" {
		t.Skip("requires MYSQL_XUGU_TEST_SOURCE_DSN")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cfg, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	require.NotEmpty(t, cfg.DBName)
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	var version, originalMode string
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT VERSION(),@@SESSION.sql_mode").Scan(&version, &originalMode))
	t.Logf("MySQL %s", version)
	_, err = conn.ExecContext(ctx, "SET SESSION sql_mode='ALLOW_INVALID_DATES'")
	require.NoError(t, err)
	defer func() {
		if _, err := conn.ExecContext(ctx, "SET SESSION sql_mode=?", originalMode); err != nil {
			t.Errorf("reset fixture session mode: %v", err)
		}
	}()
	prefix := "xg_src_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:18]
	create := func(t *testing.T, name, body string) {
		t.Helper()
		_, err := conn.ExecContext(ctx, "CREATE TABLE "+mysqlOracleIdent(name)+" "+body)
		require.NoError(t, err)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := db.ExecContext(ctx, "DROP TABLE "+mysqlOracleIdent(name)); err != nil {
				t.Errorf("cleanup %s: %v", name, err)
			}
		})
	}
	// Exercise conversion from caller-supplied text protocol options.
	cfg.ParseTime = true
	cfg.InterpolateParams = true
	r, err := NewMySQLForXugu(cfg.FormatDSN(), cfg.DBName, ConnPoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { r.Close() })
	table := prefix + "_data"
	q := mysqlOracleIdent(table)
	create(t, table, `(Id BIGINT PRIMARY KEY AUTO_INCREMENT, UnsignedVal BIGINT UNSIGNED,
		Elapsed TIME(6), DayVal DATE, TimeVal DATETIME(6), Choice ENUM('','ok'),
		Amount DECIMAL(22,4), Payload BLOB, Label VARCHAR(40))
		ENGINE=InnoDB AUTO_INCREMENT=901 DEFAULT CHARSET=utf8mb4`)
	_, err = conn.ExecContext(ctx, "INSERT INTO "+q+` (Id,UnsignedVal,Elapsed,DayVal,TimeVal,Choice,Amount,Payload,Label)
		VALUES (17,9223372036854775807,'23:59:59.999999','2024-02-29','2024-02-29 22:11:00.123456','','9007199254740993.0123',X'00FF8041','虚谷  '),
		(18,9223372036854775808,'-00:00:00.000001','2024-00-15','2023-02-29 01:02:03','undeclared',NULL,NULL,'𐐷'),
		(19,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL),
		(20,NULL,NULL,NULL,NULL,'ok',NULL,NULL,NULL)`)
	require.NoError(t, err)
	info, err := r.GetTableDDLInfo(ctx, table)
	require.NoError(t, err)
	require.Equal(t, "901", info.Columns[0].XuguIdentityNext)
	_, err = conn.ExecContext(ctx, "ALTER TABLE "+q+" AUTO_INCREMENT=1701")
	require.NoError(t, err)
	info, err = r.GetTableDDLInfo(ctx, table)
	require.NoError(t, err)
	require.Equal(t, "1701", info.Columns[0].XuguIdentityNext)
	r.PrepareMySQLXuguRead(info)
	columns, types, rows, err := r.ReadPage(ctx, table, []string{"Id"}, 0, 10)
	require.NoError(t, err)
	require.Equal(t, []string{"Id", "UnsignedVal", "Elapsed", "DayVal", "TimeVal", "Choice", "Amount", "Payload", "Label"}, columns)
	require.Equal(t, "ENUM", types[5])
	require.Len(t, rows, 4)
	require.Equal(t, []byte("23:59:59.999999"), rows[0][2])
	require.Equal(t, []byte("2024-02-29 22:11:00.123456"), rows[0][4])
	require.Equal(t, MySQLXuguEnumOrdinal(1), rows[0][5])
	require.Equal(t, []byte("9007199254740993.0123"), rows[0][6])
	require.Equal(t, []byte{0, 255, 128, 65}, rows[0][7])
	require.Equal(t, []byte("虚谷  "), rows[0][8])
	invalidValues := []any{[]byte("9223372036854775808"), []byte("-00:00:00.000001"), []byte("2024-00-15"), []byte("2023-02-29 01:02:03.000000")}
	require.Equal(t, invalidValues, rows[1][1:5])
	require.Equal(t, MySQLXuguEnumOrdinal(0), rows[1][5])
	require.Equal(t, []byte("𐐷"), rows[1][8])
	require.Nil(t, rows[2][5])
	require.Equal(t, MySQLXuguEnumOrdinal(2), rows[3][5])
	var streamed []any
	span := &MySQLScanRange{Key: "Id", Lower: "17", Upper: "20"}
	require.NoError(t, r.StreamMySQLTable(ctx, table, span, 2, func(_, types []string, rows [][]any) error {
		require.Equal(t, "ENUM", types[5])
		for _, row := range rows {
			streamed = append(streamed, row[5])
			if row[5] == MySQLXuguEnumOrdinal(0) {
				require.Equal(t, invalidValues, row[1:5])
			}
		}
		return nil
	}))
	require.ElementsMatch(t, []any{MySQLXuguEnumOrdinal(1), MySQLXuguEnumOrdinal(0), nil, MySQLXuguEnumOrdinal(2)}, streamed)
	t.Run("duplicate identity across partitions", func(t *testing.T) {
		name := prefix + "_identity"
		create(t, name, `(FIELDID INT NOT NULL AUTO_INCREMENT, Bucket INT NOT NULL, PRIMARY KEY (FIELDID, Bucket))
			ENGINE=InnoDB PARTITION BY RANGE COLUMNS(Bucket)
			(PARTITION p_low VALUES LESS THAN (10), PARTITION p_high VALUES LESS THAN (MAXVALUE))`)
		insert := "INSERT INTO " + mysqlOracleIdent(name) + " (FIELDID, Bucket) VALUES "
		_, err := conn.ExecContext(ctx, insert+"(7,1),(8,11)")
		require.NoError(t, err)
		info, err := r.GetTableDDLInfo(ctx, name)
		require.NoError(t, err)
		require.True(t, info.Columns[0].NeedsMySQLXuguIdentityProbe())
		columns, err := r.MySQLXuguDuplicateIdentityColumns(ctx, info)
		require.NoError(t, err)
		require.Empty(t, columns)

		_, err = conn.ExecContext(ctx, insert+"(7,11)")
		require.NoError(t, err)
		columns, err = r.MySQLXuguDuplicateIdentityColumns(ctx, info)
		require.NoError(t, err)
		require.Equal(t, []string{"FIELDID"}, columns)
	})
	t.Run("range column bounds and physical counts", func(t *testing.T) {
		name := prefix + "_range"
		create(t, name, `(Bucket INT NOT NULL, Payload INT, Choice ENUM('','ok')) ENGINE=InnoDB PARTITION BY RANGE COLUMNS(Bucket)
			(PARTITION p_neg VALUES LESS THAN (0), PARTITION p_low VALUES LESS THAN (10),
			 PARTITION p_empty VALUES LESS THAN (20), PARTITION p_tail VALUES LESS THAN (MAXVALUE))`)
		_, err := conn.ExecContext(ctx, "INSERT INTO "+mysqlOracleIdent(name)+" VALUES (-5,1,''),(0,2,'undeclared'),(9,3,NULL),(20,4,'ok')")
		require.NoError(t, err)
		spec, err := r.PartitionMetadata(ctx, name)
		require.NoError(t, err)
		require.NotNil(t, spec)
		require.Empty(t, spec.Unsupported)
		require.Equal(t, "RANGE COLUMNS", spec.Method)
		require.Equal(t, "Bucket", spec.Keys[0].Column)
		require.Len(t, spec.Partitions, 4)
		bounds := []PartitionValue{{Kind: "minvalue"}, {Kind: "number", Text: "0"}, {Kind: "number", Text: "10"}, {Kind: "number", Text: "20"}, {Kind: "maxvalue"}}
		names := []string{"p_neg", "p_low", "p_empty", "p_tail"}
		for i, part := range spec.Partitions {
			require.Equal(t, names[i], part.Name)
			require.Equal(t, i+1, part.Ordinal)
			require.Equal(t, []PartitionValue{bounds[i]}, part.Lower)
			require.Equal(t, []PartitionValue{bounds[i+1]}, part.Upper)
			require.True(t, part.LowerInclusive)
			require.False(t, part.UpperInclusive)
		}
		counts, err := r.CountPartitionRows(ctx, name, spec)
		require.NoError(t, err)
		require.Equal(t, map[string]int64{cfg.DBName + ".p_neg": 1, cfg.DBName + ".p_low": 2, cfg.DBName + ".p_empty": 0, cfg.DBName + ".p_tail": 1}, counts)
		var choices []any
		require.NoError(t, r.StreamPartitionRows(ctx, name, 2, func(_, types []string, rows [][]any) error {
			require.Equal(t, "ENUM", types[2])
			for _, row := range rows {
				choices = append(choices, row[2])
			}
			return nil
		}))
		require.ElementsMatch(t, []any{MySQLXuguEnumOrdinal(1), MySQLXuguEnumOrdinal(0), nil, MySQLXuguEnumOrdinal(2)}, choices)
	})
	t.Run("floating point values across read paths", func(t *testing.T) {
		name := prefix + "_floats"
		create(t, name, `(Bucket INT PRIMARY KEY, SingleVal FLOAT, DoubleVal DOUBLE)
			ENGINE=InnoDB PARTITION BY RANGE COLUMNS(Bucket)
			(PARTITION p_low VALUES LESS THAN (10), PARTITION p_tail VALUES LESS THAN (MAXVALUE))`)
		_, err := conn.ExecContext(ctx, "INSERT INTO "+mysqlOracleIdent(name)+" VALUES (1,1.00000011920928955078125,1.0000000000000002)")
		require.NoError(t, err)
		check := func(columns, types []string, rows [][]any) error {
			require.Equal(t, []string{"Bucket", "SingleVal", "DoubleVal"}, columns)
			require.Equal(t, []string{"INT", "FLOAT", "DOUBLE"}, types)
			require.Equal(t, [][]any{{int64(1), math.Nextafter32(1, 2), math.Nextafter(1, 2)}}, rows)
			return nil
		}
		columns, types, rows, err := r.ReadPage(ctx, name, []string{"Bucket"}, 0, 2)
		require.NoError(t, err)
		require.NoError(t, check(columns, types, rows))
		require.NoError(t, r.StreamMySQLTable(ctx, name, nil, 2, check))
		require.NoError(t, r.StreamPartitionRows(ctx, name, 2, check))
	})
}

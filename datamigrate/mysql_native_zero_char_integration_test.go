package datamigrate

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNativeMySQLZeroLengthChar(t *testing.T) {
	f := nativeTestFixture(t)
	nativeExec(t, f.src,
		"CREATE TABLE items(id INT PRIMARY KEY, flag CHAR(0) NOT NULL DEFAULT '', note VARCHAR(0), control_value VARCHAR(8)) ENGINE=InnoDB",
		"INSERT INTO items(id,note,control_value) VALUES(1,'',' '),(2,NULL,''),(3,'','plain')")
	for _, content := range []string{"both", "schema_only", "data_only"} {
		cfg := Config{
			Mode: "include", Filter: "items", Content: content,
			ValidateData: content != "schema_only", OverwriteExisting: content == "schema_only",
		}
		m := f.migrator(cfg)
		p := m.PreflightPartitions(t.Context())
		require.True(t, p.Ready, "%+v", p)
		r := m.Run(t.Context())
		requireNativeReport(t, r)
		require.Equal(t, "char(0),varchar(0)", nativeScalar(t, f.dst, `SELECT GROUP_CONCAT(COLUMN_TYPE ORDER BY ORDINAL_POSITION)
			FROM information_schema.COLUMNS
			WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='items' AND COLUMN_NAME IN ('flag','note')`))
		if content == "schema_only" {
			require.Equal(t, "0", nativeScalar(t, f.dst, "SELECT COUNT(*) FROM items"))
			continue
		}
		require.Len(t, r.DataValidation.Tables, 1)
		require.EqualValues(t, "passed", r.DataValidation.Tables[0].Status)
		for i, control := range []string{" ", "", "plain"} {
			var flag, value string
			var note sql.NullString
			require.NoError(t, f.dst.QueryRow("SELECT flag,note,control_value FROM items WHERE id=?", i+1).Scan(&flag, &note, &value))
			require.Empty(t, flag)
			require.Equal(t, sql.NullString{Valid: i != 1}, note)
			require.Equal(t, control, value)
		}
		nativeExec(t, f.dst, "INSERT INTO items(id) VALUES(4)")
		require.Equal(t, "1", nativeScalar(t, f.dst, "SELECT COUNT(*) FROM items WHERE id=4 AND OCTET_LENGTH(flag)=0 AND note IS NULL"))
	}
}

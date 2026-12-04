package target

import (
	"testing"

	"dbgold/datamigrate/partition"
	"dbgold/datamigrate/source"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestXuguPartitionProfileAndInputDomains(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	w := &XuguWriter{db: db, schema: "Dst"}
	mock.ExpectQuery("SELECT VERSION() FROM DUAL").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("XuguDB 12.0.0"))
	profile, err := w.InspectPartitionProfile(t.Context())
	require.NoError(t, err)
	require.Equal(t, "Dst", profile.Schema)
	require.True(t, profile.Features["inline_xugu"])
	require.True(t, profile.Features[partition.FeatureRange])

	mock.ExpectQuery("SELECT VERSION() FROM DUAL").WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("XuguDB 11.0.0"))
	_, err = w.InspectPartitionProfile(t.Context())
	require.ErrorContains(t, err, "分区适配需要虚谷 V12")

	p := &partition.Plan{Rule: "mysql-xugu-native-partitions", Target: &source.PartitionSpec{Method: "RANGE"}, KeyColumns: []partition.KeyColumnDomain{{Column: "At", DataType: "DATE"}}}
	for _, tc := range []struct {
		kind    string
		notNull bool
		valid   bool
	}{{"DATE", true, true}, {"DATE", false, false}, {"VARCHAR", true, false}} {
		mock.ExpectQuery(xuguColumnCatalog).WithArgs("Dst", "Events").WillReturnRows(sqlmock.NewRows([]string{"name", "type", "scale", "varying", "notnull", "serial", "generated", "timestamp", "def", "ordinal", "onnull", "next", "step", "cycle"}).AddRow("At", tc.kind, 10, false, tc.notNull, false, false, nil, nil, 0, 0, nil, nil, nil))
		err := VerifyPartitionKeyColumns(t.Context(), w, "Events", p)
		if tc.valid {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "漂移")
		}
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

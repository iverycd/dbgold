package cdc

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"

	"github.com/go-mysql-org/go-mysql/replication"
	"github.com/stretchr/testify/require"
)

func cutoverTestScope() sourceScope {
	return sourceDependencyScope("app", []string{"items"}, []sourceDependency{
		{Child: sourceTable{"app", "items"}, Parent: sourceTable{"geo", "parent"}, OnDelete: "CASCADE"},
	})
}

func TestCutoverVerifiesOnlyCommittedRows(t *testing.T) {
	for _, tc := range []struct {
		name     string
		table    sourceTable
		kind     replication.EventType
		rollback bool
		want     string
	}{
		{"selected", sourceTable{"app", "items"}, replication.WRITE_ROWS_EVENTv2, false, "停写边界"},
		{"other schema", sourceTable{"other", "items"}, replication.DELETE_ROWS_EVENTv2, false, ""},
		{"other table", sourceTable{"app", "other"}, replication.UPDATE_ROWS_EVENTv2, false, ""},
		{"rollback", sourceTable{"app", "items"}, replication.DELETE_ROWS_EVENTv2, true, ""},
		{"cascade", sourceTable{"geo", "parent"}, replication.DELETE_ROWS_EVENTv2, false, "级联"},
		{"parent insert", sourceTable{"geo", "parent"}, replication.WRITE_ROWS_EVENTv2, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, head := Position{File: "bin.000001", Pos: 4}, Position{File: "bin.000001", Pos: 84}
			scan, err := newIntervalScanner(start, head, cutoverTestScope(), true)
			require.NoError(t, err)
			require.NoError(t, scan.consume(captureQuery("BEGIN", 24)))
			require.NoError(t, scan.consume(captureEvent(replication.TABLE_MAP_EVENT, 44, &replication.TableMapEvent{Schema: []byte("app"), Table: []byte("items")})))
			require.NoError(t, scan.consume(captureRow(tc.kind, tc.table, 64)))
			end := captureEvent(replication.XID_EVENT, 84, &replication.XIDEvent{})
			if tc.rollback {
				end = captureQuery("ROLLBACK", 84)
			}
			err = scan.consume(end)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				require.Error(t, scan.finish())
			} else {
				require.NoError(t, err)
				require.NoError(t, scan.finish())
			}
		})
	}
}

func TestCutoverRequiresContinuousPhysicalEventsAndClosedEnd(t *testing.T) {
	start := Position{File: "mysql-bin.000005", Pos: 100}
	head := Position{File: "mysql-bin.000006", Pos: 24}
	for _, bad := range []Position{
		{File: "new-bin.000006", Pos: 24}, {File: start.File, Pos: 99}, {File: "mysql-bin.000004", Pos: 200}, {Pos: 44},
	} {
		_, err := newIntervalScanner(start, bad, cutoverTestScope(), true)
		require.ErrorContains(t, err, "物理位点")
	}
	scan, err := newIntervalScanner(start, head, cutoverTestScope(), true)
	require.NoError(t, err)
	require.NoError(t, scan.consume(captureEvent(replication.HEARTBEAT_EVENT, 500, &replication.HeartbeatEvent{})))
	require.Equal(t, start, scan.pos)
	rotate := captureEvent(replication.ROTATE_EVENT, 120, &replication.RotateEvent{NextLogName: []byte(head.File), Position: 4})
	rotate.Header.Timestamp = 0
	require.ErrorContains(t, scan.consume(rotate), "人工轮转")
	rotate.Header.Timestamp = 2
	require.ErrorContains(t, scan.consume(captureQuery("BEGIN", 121)), "不连续")
	require.NoError(t, scan.consume(rotate))
	require.Equal(t, Position{File: head.File, Pos: 4}, scan.pos)
	rotate.Header.Timestamp = 0
	require.NoError(t, scan.consume(rotate))
	require.NoError(t, scan.consume(captureEvent(replication.FORMAT_DESCRIPTION_EVENT, 24, &replication.FormatDescriptionEvent{})))
	require.NoError(t, scan.finish())
	other, err := newIntervalScanner(start, Position{File: start.File, Pos: 120}, cutoverTestScope(), true)
	require.NoError(t, err)
	require.NoError(t, other.consume(captureQuery("BEGIN", 120)))
	require.ErrorContains(t, other.finish(), "完整事务边界")
	require.ErrorContains(t, other.consume(captureQuery("COMMIT", 140)), "越过")
}

func TestCutoverGTIDPhysicalCoverage(t *testing.T) {
	const sid = "11111111-1111-1111-1111-111111111111"
	start := Position{File: "bin.1", Pos: 4, GTID: sid + ":1"}
	head := Position{File: "bin.1", Pos: 44, GTID: sid + ":1-2"}
	for _, tc := range []struct {
		gno      int64
		accepted bool
	}{{2, true}, {3, false}} {
		scan, err := newIntervalScanner(start, head, cutoverTestScope(), true)
		require.NoError(t, err)
		require.NoError(t, scan.consume(captureEvent(replication.GTID_EVENT, 24, &replication.GTIDEvent{SID: bytes.Repeat([]byte{0x11}, 16), GNO: tc.gno})))
		require.NoError(t, scan.consume(captureQuery("ALTER TABLE app.other ADD c INT", 44)))
		if tc.accepted {
			require.NoError(t, scan.finish())
		} else {
			require.ErrorContains(t, scan.finish(), "GTID")
		}
	}
	head.GTID = start.GTID
	scan, err := newIntervalScanner(start, head, cutoverTestScope(), true)
	require.NoError(t, err)
	require.False(t, scan.atHead(), "equal GTIDs do not bypass a physical interval")
	require.ErrorContains(t, scan.consume(captureQuery("DROP TABLE app.items", 24)), "源 DDL")
	head.GTID = sid + ":2"
	_, err = newIntervalScanner(start, head, cutoverTestScope(), true)
	require.ErrorContains(t, err, "回退")
}

func TestHistoricalScanAndCutoverRejectUnsupportedWireEvents(t *testing.T) {
	for _, cutover := range []bool{false, true} {
		for _, ev := range []*replication.BinlogEvent{
			captureEvent(replication.TRANSACTION_PAYLOAD_EVENT, 24, &replication.GenericEvent{}),
			captureQuery("UPDATE app.items SET v=123", 24),
			captureEvent(replication.INCIDENT_EVENT, 24, &replication.GenericEvent{}),
			captureEvent(replication.QUERY_EVENT, 24, &replication.GenericEvent{Data: []byte{1, 2, 3}}),
			captureQuery("TRUNCATE TABLE geo.parent", 24),
		} {
			scan, err := newIntervalScanner(Position{File: "bin.1", Pos: 4}, Position{File: "bin.1", Pos: 24}, cutoverTestScope(), cutover)
			require.NoError(t, err)
			require.Error(t, scan.consume(ev))
			require.False(t, scan.atHead())
		}
	}
}

func TestCutoverNoNetworkForInvalidScopeOrCancelledScan(t *testing.T) {
	start := Position{File: "bin.1", Pos: 4}
	_, err := VerifyTableCutover(t.Context(), Config{}, Position{})
	require.ErrorContains(t, err, "物理位点")
	_, err = VerifyTableCutover(t.Context(), Config{}, start)
	require.ErrorContains(t, err, "有效表清单")
	_, err = TableCutoverDependencies(t.Context(), Config{TableNames: []string{"missing"}})
	require.ErrorContains(t, err, "快照")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = VerifyTableCutover(ctx, Config{}, start)
	require.ErrorIs(t, err, context.Canceled)
	err = scanSourceInterval(ctx, Config{}, start, start, cutoverTestScope(), true, nil)
	require.ErrorIs(t, err, context.Canceled)
	var updates []Position
	err = validateSchemaIntervalWithProgress(t.Context(), Config{}, start, start, func(pos, head Position) { updates = append(updates, pos) })
	require.NoError(t, err)
	require.Equal(t, []Position{start, start}, updates)
}

func wireIntervalEvent(kind replication.EventType, start uint32, body []byte) *replication.BinlogEvent {
	wire := make([]byte, replication.EventHeaderSize+len(body))
	binary.LittleEndian.PutUint32(wire, 1)
	wire[4] = byte(kind)
	binary.LittleEndian.PutUint32(wire[5:], 1)
	binary.LittleEndian.PutUint32(wire[9:], uint32(len(wire)))
	binary.LittleEndian.PutUint32(wire[13:], start+uint32(len(wire)))
	copy(wire[replication.EventHeaderSize:], body)
	h := &replication.EventHeader{}
	if err := h.Decode(wire); err != nil {
		panic(err)
	}
	return &replication.BinlogEvent{Header: h, RawData: wire, Event: &replication.GenericEvent{Data: body}}
}

// Exercise the real go-mysql decoder, including its private table-id cache.
// No source connection, row values or target driver are needed here.
func TestCutoverWireDecoderUsesTableMapsAndRejectsPartialRows(t *testing.T) {
	for _, tc := range []struct {
		name       string
		bitmap     byte
		missingMap bool
		want       string
	}{
		{"full", 1, false, "停写边界"},
		{"partial", 0, false, "部分行镜像"},
		{"missing map", 1, true, "表映射"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			format := make([]byte, 57+42+5)
			format[0] = 4
			copy(format[2:], "8.0.35")
			format[56] = replication.EventHeaderSize
			format[57+replication.TABLE_MAP_EVENT-1] = 8
			format[57+replication.WRITE_ROWS_EVENTv2-1] = 10
			init := wireIntervalEvent(replication.FORMAT_DESCRIPTION_EVENT, 4, format)
			begin := wireIntervalEvent(replication.QUERY_EVENT, init.Header.LogPos, append(make([]byte, 14), "BEGIN"...))
			table := []byte{1, 0, 0, 0, 0, 0, 0, 0, 3, 'a', 'p', 'p', 0, 5, 'i', 't', 'e', 'm', 's', 0, 1, 3, 0, 0}
			tableMap := wireIntervalEvent(replication.TABLE_MAP_EVENT, begin.Header.LogPos, table)
			rowStart := tableMap.Header.LogPos
			if tc.missingMap {
				rowStart = begin.Header.LogPos
			}
			row := wireIntervalEvent(replication.WRITE_ROWS_EVENTv2, rowStart, []byte{1, 0, 0, 0, 0, 0, 1, 0, 2, 0, 1, tc.bitmap, 0, 77, 0, 0, 0})
			end := wireIntervalEvent(replication.XID_EVENT, row.Header.LogPos, make([]byte, 8))
			scan, err := newIntervalScanner(Position{File: "bin.1", Pos: 4}, Position{File: "bin.1", Pos: end.Header.LogPos}, cutoverTestScope(), true)
			require.NoError(t, err)
			require.NoError(t, scan.consume(init))
			require.NoError(t, scan.consume(begin))
			if !tc.missingMap {
				require.NoError(t, scan.consume(tableMap))
			}
			err = scan.consume(row)
			if err == nil {
				require.Empty(t, row.Event.(*replication.RowsEvent).Rows)
				err = scan.consume(end)
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

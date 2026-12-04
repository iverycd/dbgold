//go:build integration

package xugu

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"testing"
	"time"

	"gitee.com/XuguDB/go-xugu-driver/types"
)

func TestIntegrationTemporalTypesReadWrite(t *testing.T) {
	db, err := sql.Open(DriverName, testDSN()+";DATETYPE=date")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}

	tbl := fmt.Sprintf("T_GO_TEMP_%d", time.Now().UnixNano()%1_000_000)
	ddl := fmt.Sprintf(`create table %s (
		id int,
		d date,
		t time,
		dt datetime,
		twtz time with time zone,
		dtwtz datetime with time zone
	)`, tbl)
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("create: %v", err)
	}
	defer db.Exec("drop table " + tbl)

	bj := types.FixedZoneFromMinutes(480)
	wantDT := time.Date(2020, 1, 2, 15, 4, 5, 123*1_000_000, time.UTC)
	wantDTTZ := time.Date(2020, 1, 2, 15, 4, 5, 123*1_000_000, bj)

	// DATE/TIME 用字符串绑定（time.Time 默认走 DATETIME 线型，灌 DATE 列会错位）。
	_, err = db.Exec(
		"insert into "+tbl+" values(?,?,?,?,?,?)",
		int64(1),
		"2020-01-02",
		"15:04:05.123",
		wantDT,
		"15:04:05.123+08:00",
		wantDTTZ,
	)
	if err != nil {
		t.Fatalf("insert params: %v", err)
	}

	t.Run("date_mode_scan", func(t *testing.T) {
		var (
			id   int64
			d    time.Time
			tm   string
			dt   time.Time
			twtz time.Time
			dttz time.Time
		)
		err := db.QueryRow("select id,d,t,dt,twtz,dtwtz from "+tbl+" where id=1").
			Scan(&id, &d, &tm, &dt, &twtz, &dttz)
		if err != nil {
			t.Fatal(err)
		}
		assertDateWall(t, d, 2020, 1, 2)
		if tm != "15:04:05.123" && tm != "15:04:05" {
			t.Fatalf("time %q", tm)
		}
		assertDateTimeWall(t, dt, 2020, 1, 2, 15, 4, 5)
		t.Logf("dt ns=%d equal=%v", dt.Nanosecond(), dt.Equal(wantDT))
		if twtz.Hour() != 15 || twtz.Minute() != 4 || twtz.Second() != 5 {
			t.Fatalf("time_tz wall %v", twtz)
		}
		_, toff := twtz.Zone()
		if toff != 480*60 {
			t.Errorf("time_tz offset %d", toff)
		}
		t.Logf("twtz ns=%d", twtz.Nanosecond())
		assertDateTimeWall(t, dttz, 2020, 1, 2, 15, 4, 5)
		_, off := dttz.Zone()
		if off != 480*60 {
			t.Errorf("datetime_tz offset want +08:00 got %d sec", off)
		}
		t.Logf("dtwtz ns=%d equal=%v", dttz.Nanosecond(), dttz.Equal(wantDTTZ))
	})

	t.Run("char_mode_scan", func(t *testing.T) {
		ctx := context.Background()
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		err = conn.Raw(func(driverConn interface{}) error {
			c := driverConn.(*Conn)
			if err := c.SetDateType("char"); err != nil {
				return err
			}
			defer func() { _ = c.SetDateType("date") }()

			rows, err := c.Query("select d,t,dt,twtz,dtwtz from "+tbl+" where id=1", nil)
			if err != nil {
				return err
			}
			defer rows.Close()
			dest := make([]driver.Value, 5)
			if err := rows.Next(dest); err != nil {
				return err
			}
			t.Logf("char row: %#v", dest)
			expectStringExactOr(t, dest[0], "2020-01-02")
			expectStringPrefix(t, dest[1], "15:04:05")
			expectStringPrefix(t, dest[2], "2020-01-02 15:04:05")
			expectStringPrefix(t, dest[3], "15:04:05")
			if s, ok := dest[3].(string); ok && s != "15:04:05.123+08:00" && s != "15:04:05+08:00" {
				t.Errorf("twtz char %q", s)
			}
			expectStringPrefix(t, dest[4], "2020-01-02 15:04:05")
			if s, ok := dest[4].(string); ok {
				if !(containsTZ(s, "+08:00") || containsTZ(s, "+08")) {
					t.Errorf("dtwtz missing +08:00: %q", s)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("rewrite_datetime_tz_param", func(t *testing.T) {
		neg := types.FixedZoneFromMinutes(-300)
		v := time.Date(2021, 6, 15, 8, 9, 10, 456*1_000_000, neg)
		if _, err := db.Exec("update "+tbl+" set dtwtz=? where id=1", v); err != nil {
			t.Fatalf("update dtwtz: %v", err)
		}
		var got time.Time
		if err := db.QueryRow("select dtwtz from " + tbl + " where id=1").Scan(&got); err != nil {
			t.Fatal(err)
		}
		t.Logf("rewritten dtwtz=%v off=%d ns=%d", got, zoneOff(got), got.Nanosecond())
		assertDateTimeWall(t, got, 2021, 6, 15, 8, 9, 10)
		if zoneOff(got) != -300*60 {
			t.Errorf("offset want -05:00 got %d", zoneOff(got))
		}
	})

	t.Run("date_param_as_string_and_datetime_param", func(t *testing.T) {
		_, err := db.Exec(
			"insert into "+tbl+" values(?,?,?,?,?,?)",
			int64(2),
			"2021-03-04",
			"01:02:03",
			time.Date(2021, 3, 4, 1, 2, 3, 0, time.UTC),
			"01:02:03+00:00",
			time.Date(2021, 3, 4, 1, 2, 3, 0, time.UTC),
		)
		if err != nil {
			t.Fatal(err)
		}
		var d, dt time.Time
		var tm string
		if err := db.QueryRow("select d,t,dt from "+tbl+" where id=2").Scan(&d, &tm, &dt); err != nil {
			t.Fatal(err)
		}
		assertDateWall(t, d, 2021, 3, 4)
		assertDateTimeWall(t, dt, 2021, 3, 4, 1, 2, 3)
		t.Logf("row2 t=%q", tm)
	})
}

func assertDateWall(t *testing.T, got time.Time, y int, m time.Month, d int) {
	t.Helper()
	if got.Year() != y || got.Month() != m || got.Day() != d {
		t.Fatalf("date wall got %v want %04d-%02d-%02d", got, y, m, d)
	}
}

func assertDateTimeWall(t *testing.T, got time.Time, y int, m time.Month, d, h, mi, s int) {
	t.Helper()
	if got.Year() != y || got.Month() != m || got.Day() != d ||
		got.Hour() != h || got.Minute() != mi || got.Second() != s {
		t.Fatalf("datetime wall got %v", got)
	}
}

func expectStringPrefix(t *testing.T, v driver.Value, prefix string) {
	t.Helper()
	s, ok := v.(string)
	if !ok {
		t.Errorf("want string got %T %v", v, v)
		return
	}
	if len(s) < len(prefix) || s[:len(prefix)] != prefix {
		t.Errorf("want prefix %q got %q", prefix, s)
	}
}

func expectStringExactOr(t *testing.T, v driver.Value, want string) {
	t.Helper()
	s, ok := v.(string)
	if !ok || s != want {
		t.Errorf("want %q got %T %v", want, v, v)
	}
}

func containsTZ(s, sub string) bool {
	return len(s) >= len(sub) && (s[len(s)-len(sub):] == sub || len(s) > 0 && findSub(s, sub))
}

func findSub(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func zoneOff(t time.Time) int {
	_, o := t.Zone()
	return o
}

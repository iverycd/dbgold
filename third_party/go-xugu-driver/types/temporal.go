package types

import (
	"encoding/binary"
	"fmt"
	"time"
)

var epoch = time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)

func EncodeDate(t time.Time) []byte {
	day := t
	if t.Location() != time.UTC && t.Location() != time.Local {
		day = t.UTC()
	}
	day = time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	days := int32(day.Sub(epoch).Hours() / 24)
	return packI32(days)
}

func DecodeDate(data []byte) (time.Time, error) {
	if len(data) < 4 {
		return time.Time{}, fmt.Errorf("DATE truncated")
	}
	d := int32(binary.BigEndian.Uint32(data[:4]))
	return epoch.AddDate(0, 0, int(d)), nil
}

func EncodeTime(d time.Duration) []byte {
	return packI32(int32(d.Milliseconds()))
}

func DecodeTime(data []byte) (string, error) {
	if len(data) < 4 {
		return "", fmt.Errorf("TIME truncated")
	}
	ms := int(int32(binary.BigEndian.Uint32(data[:4]))) % 86_400_000
	if ms < 0 {
		ms += 86_400_000
	}
	h := ms / 3_600_000
	ms -= h * 3_600_000
	min := ms / 60_000
	ms -= min * 60_000
	sec := ms / 1000
	milli := ms % 1000
	if milli > 0 {
		return fmt.Sprintf("%02d:%02d:%02d.%03d", h, min, sec, milli), nil
	}
	return fmt.Sprintf("%02d:%02d:%02d", h, min, sec), nil
}

// formatTimeChar renders TIME for DATETYPE=char (XG-TYPE-DT03: .mmm only if non-zero).
func formatTimeChar(t time.Time) string {
	milli := t.Nanosecond() / 1_000_000
	if milli > 0 {
		return fmt.Sprintf("%02d:%02d:%02d.%03d", t.Hour(), t.Minute(), t.Second(), milli)
	}
	return fmt.Sprintf("%02d:%02d:%02d", t.Hour(), t.Minute(), t.Second())
}

// formatTimeTZChar renders TIME_TZ for DATETYPE=char.
func formatTimeTZChar(t time.Time) string {
	return formatTimeChar(t) + t.Format("-07:00")
}

// formatDateTimeChar renders DATETIME for DATETYPE=char.
func formatDateTimeChar(t time.Time) string {
	milli := t.Nanosecond() / 1_000_000
	if milli > 0 {
		return t.Format("2006-01-02 15:04:05") + fmt.Sprintf(".%03d", milli)
	}
	return t.Format("2006-01-02 15:04:05")
}

// formatDateTimeTZChar renders DATETIME_TZ for DATETYPE=char.
func formatDateTimeTZChar(t time.Time) string {
	return formatDateTimeChar(t) + t.Format("-07:00")
}

func EncodeDateTime(t time.Time) []byte {
	return EncodeDateTimeWall(t, nil)
}

// EncodeDateTimeWall packs DATETIME.
// loc==nil: absolute UTC instant. loc!=nil: wall clock in loc packed as UTC epoch ms (old-driver LOC).
func EncodeDateTimeWall(t time.Time, loc *time.Location) []byte {
	var utc time.Time
	if loc != nil {
		w := t.In(loc)
		utc = time.Date(w.Year(), w.Month(), w.Day(), w.Hour(), w.Minute(), w.Second(), w.Nanosecond(), time.UTC)
	} else if t.Location() != time.UTC {
		utc = t.UTC()
	} else {
		utc = t
	}
	ms := utc.Sub(epoch).Milliseconds()
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, uint64(ms))
	return b
}

// AttachLocation retags wall-clock components with loc without converting the instant numbers.
// Used for naive DATE/DATETIME when LOC is set. nil loc leaves t unchanged.
func AttachLocation(t time.Time, loc *time.Location) time.Time {
	if loc == nil {
		return t
	}
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), loc)
}

// FormatTimeParamString formats time.Time for CHAR bind: always ms + offset.
// If loc != nil, converts with In(loc) first (session LOC). Example: 2020-01-02 15:04:05.123+08:00
func FormatTimeParamString(t time.Time, loc *time.Location) string {
	if loc != nil {
		t = t.In(loc)
	}
	return t.Format("2006-01-02 15:04:05.000-07:00")
}

func DecodeDateTime(data []byte) (time.Time, error) {
	if len(data) < 8 {
		return time.Time{}, fmt.Errorf("DATETIME truncated")
	}
	raw := int64(binary.BigEndian.Uint64(data[:8]))
	return epoch.Add(time.Duration(normalizeDateTimeRaw(raw)) * time.Millisecond), nil
}

// FixedZoneFromMinutes builds a FixedZone from protocol tz minutes (east+, west-).
func FixedZoneFromMinutes(tzMin int) *time.Location {
	sign := "+"
	abs := tzMin
	if tzMin < 0 {
		sign = "-"
		abs = -tzMin
	}
	name := fmt.Sprintf("%s%02d:%02d", sign, abs/60, abs%60)
	return time.FixedZone(name, tzMin*60)
}

const dayMs = int64(24 * 3600 * 1000)

func normDayMs(ms int64) int64 {
	ms %= dayMs
	if ms < 0 {
		ms += dayMs
	}
	return ms
}

// EncodeTimeTZ packs TYPE_TIME_TZ.
// Wire T is UTC milliseconds-of-day; tz is display offset minutes (live server / xc-driver).
// tod is the wall-clock duration in that offset zone.
func EncodeTimeTZ(tod time.Duration, tzMin int16) []byte {
	localMs := tod.Milliseconds()
	utcMs := normDayMs(localMs - int64(tzMin)*60*1000)
	b := make([]byte, 6)
	binary.BigEndian.PutUint32(b[0:4], uint32(int32(utcMs)))
	binary.BigEndian.PutUint16(b[4:6], uint16(tzMin))
	return b
}

// DecodeTimeTZ unpacks TYPE_TIME_TZ: UTC ms-of-day + offset → wall clock in FixedZone.
func DecodeTimeTZ(data []byte) (time.Time, error) {
	if len(data) < 6 {
		return time.Time{}, fmt.Errorf("TIME_TZ truncated")
	}
	utcMs := int64(int32(binary.BigEndian.Uint32(data[:4])))
	tzMin := int16(binary.BigEndian.Uint16(data[4:6]))
	localMs := normDayMs(utcMs + int64(tzMin)*60*1000)
	h := int(localMs / 3_600_000)
	rem := int(localMs % 3_600_000)
	min := rem / 60_000
	rem %= 60_000
	sec := rem / 1000
	milli := rem % 1000
	loc := FixedZoneFromMinutes(int(tzMin))
	return time.Date(0, 1, 1, h, min, sec, milli*1_000_000, loc), nil
}

// EncodeDateTimeTZ packs TYPE_DATETIME_TZ: i64be epoch-ms + i16be offset minutes.
func EncodeDateTimeTZ(t time.Time) []byte {
	_, off := t.Zone()
	tzMin := int16(off / 60)
	utc := t.UTC()
	ms := utc.Sub(epoch).Milliseconds()
	b := make([]byte, 10)
	binary.BigEndian.PutUint64(b[0:8], uint64(ms))
	binary.BigEndian.PutUint16(b[8:10], uint16(tzMin))
	return b
}

// DecodeDateTimeTZ unpacks TYPE_DATETIME_TZ: absolute TS + display offset.
func DecodeDateTimeTZ(data []byte) (time.Time, error) {
	if len(data) < 10 {
		return time.Time{}, fmt.Errorf("DATETIME_TZ truncated")
	}
	raw := int64(binary.BigEndian.Uint64(data[:8]))
	tzMin := int16(binary.BigEndian.Uint16(data[8:10]))
	utc := epoch.Add(time.Duration(normalizeDateTimeRaw(raw)) * time.Millisecond)
	return utc.In(FixedZoneFromMinutes(int(tzMin))), nil
}

func normalizeDateTimeRaw(raw int64) int64 {
	abs := raw
	if abs < 0 {
		abs = -abs
	}
	if abs > 100_000_000_000_000 {
		return raw / 1000
	}
	if abs >= 100_000_000 && abs < 100_000_000_000 {
		return raw * 1000
	}
	return raw
}

func packI32(v int32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(v))
	return b
}

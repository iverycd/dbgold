package valueconv

import (
	"fmt"
	"time"
)

// MySQL permits signed durations up to 838 hours. A target TIME column
// represents a clock time and cannot encode that full domain.
func mysqlClockTime(v any) (any, error) {
	var text string
	switch value := v.(type) {
	case string:
		text = value
	case []byte:
		text = string(value)
	case time.Time:
		if value.Nanosecond()%1000 != 0 {
			return nil, fmt.Errorf("TIME 值超过 6 位小数秒")
		}
		text = value.Format("15:04:05.999999")
	default:
		return nil, fmt.Errorf("TIME 驱动值类型不支持: %T", v)
	}
	if _, err := time.Parse("15:04:05.999999", text); err != nil || len(text) > 15 {
		return nil, fmt.Errorf("MySQL TIME 无法由目标时刻类型精确表示，仅支持 00:00:00 至 23:59:59.999999")
	}
	return text, nil
}

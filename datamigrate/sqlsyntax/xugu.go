package sqlsyntax

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// QuoteXuguString keeps text literal across both settings of the server-wide
// backslash_escape option. Q literals are native to Xugu V12.
func QuoteXuguString(s string) (string, error) {
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("虚谷文本字面量含无效 UTF-8 或 NUL")
	}
	if !strings.ContainsRune(s, '\\') {
		return QuoteString(s), nil
	}
	for _, pair := range []string{"[]", "{}", "()", "<>", "\\\\"} {
		open, close := pair[:1], pair[1:]+"'"
		if !strings.Contains(s, close) {
			return "q'" + open + s + close, nil
		}
	}
	return "", fmt.Errorf("文本包含全部虚谷 Q 引号终止符，无法安全写入 DDL")
}

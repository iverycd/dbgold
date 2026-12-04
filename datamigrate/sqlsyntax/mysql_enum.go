package sqlsyntax

import (
	"fmt"
	"strings"
)

// MySQLEnumSetMembers decodes the original case-sensitive COLUMN_TYPE labels.
func MySQLEnumSetMembers(definition, kind string) ([]string, error) {
	prefix := strings.ToLower(kind) + "("
	if !strings.HasPrefix(strings.ToLower(definition), prefix) || !strings.HasSuffix(definition, ")") {
		return nil, fmt.Errorf("缺少有效的 %s COLUMN_TYPE 元数据", kind)
	}
	text := definition[len(prefix) : len(definition)-1]
	var result []string
	for i := 0; i < len(text); {
		if text[i] != '\'' {
			return nil, fmt.Errorf("无效的 %s 成员定义", kind)
		}
		i++
		var member strings.Builder
		closed := false
		for i < len(text) {
			c := text[i]
			i++
			if c == '\'' {
				if i < len(text) && text[i] == '\'' {
					member.WriteByte('\'')
					i++
					continue
				}
				closed = true
				break
			}
			if c == '\\' && i < len(text) {
				c = text[i]
				i++
				switch c {
				case '0':
					c = 0
				case 'b':
					c = '\b'
				case 'n':
					c = '\n'
				case 'r':
					c = '\r'
				case 't':
					c = '\t'
				case 'Z':
					c = 26
				}
			}
			member.WriteByte(c)
		}
		if !closed {
			return nil, fmt.Errorf("未闭合的 %s 成员定义", kind)
		}
		result = append(result, member.String())
		if i == len(text) {
			break
		}
		if text[i] != ',' {
			return nil, fmt.Errorf("无效的 %s 成员分隔符", kind)
		}
		i++
		if i == len(text) {
			return nil, fmt.Errorf("无效的 %s 尾部分隔符", kind)
		}
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("%s 成员定义为空", kind)
	}
	return result, nil
}

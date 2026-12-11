package handler

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

type queryBatch struct {
	text          string
	line, endLine int
	words         []string
	queryAnalysis
}

func wordByte(b byte) bool {
	return b >= utf8.RuneSelf || b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

// Query scripts use client delimiters that must never reach the server. Keep
// byte positions in the original document so errors and cursor execution agree.
func splitQueryScript(text, dialect string) ([]queryBatch, error) {
	return scanQueryScript(text, dialect, -1)
}

func scanQueryScript(text, dialect string, cursor int) ([]queryBatch, error) {
	mysql := dialect == "mysql"
	tsql := dialect == "sqlserver"
	plsql := dialect == "oracle" || dialect == "dameng"
	pg := !mysql && !tsql && !plsql && dialect != "xugu"
	// PG-family products can accept both quoted PostgreSQL routines and
	// native AS/IS procedural bodies. Xugu uses native bodies as well.
	native := plsql || dialect == "xugu" || pg && dialect != "postgres"
	var batches []queryBatch
	var words []string
	start, line, startLine := 0, 1, 1
	firstCode := 0
	hasCode := false
	var proc queryProcedure
	var followingQuotedBody bool
	delim := ";"
	emit := func(end int) {
		if hasCode {
			lastCode := strings.TrimRight(text[firstCode:end], " \t\r\n")
			b := queryBatch{text: strings.TrimSpace(text[start:end]), line: startLine, endLine: startLine + strings.Count(lastCode, "\n")}
			// Trailing semicolons are part of T-SQL batches; they do not
			// change the meaning of a standalone transaction directive.
			b.words = trimQuerySemicolons(words)
			b.queryAnalysis = classifyBatch(b.words, dialect)
			if cursor >= 0 {
				batches = batches[:0]
			}
			batches = append(batches, b)
		}
		hasCode, words, followingQuotedBody = false, nil, false
		proc = queryProcedure{}
	}
	mark := func(i int) {
		if !hasCode {
			firstCode, startLine, hasCode = i, line, true
		}
	}
	for i := 0; i < len(text); {
		if i == 0 || text[i-1] == '\n' {
			j := i
			for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
				j++
			}
			directive := j < len(text) && ((mysql && (text[j] == 'd' || text[j] == 'D')) || (tsql && (text[j] == 'g' || text[j] == 'G')) || (native && text[j] == '/'))
			if directive {
				end := strings.IndexByte(text[j:], '\n')
				if end < 0 {
					end = len(text)
				} else {
					end += j
				}
				fields := strings.Fields(text[j:end])
				switch {
				case mysql && len(fields) > 0 && strings.EqualFold(fields[0], "delimiter"):
					if hasCode || len(fields) != 2 {
						return nil, fmt.Errorf("第 %d 行 DELIMITER 指令无效", line)
					}
					delim = fields[1]
				case tsql && len(fields) > 0 && strings.EqualFold(fields[0], "go") && (len(fields) == 1 || strings.HasPrefix(fields[1], "--")):
					emit(i)
					if cursor >= 0 && cursor <= end && len(batches) > 0 {
						return batches[len(batches)-1:], nil
					}
				case native && len(fields) == 1 && fields[0] == "/":
					emit(i)
					if cursor >= 0 && cursor <= end && len(batches) > 0 {
						return batches[len(batches)-1:], nil
					}
				default:
					goto ordinary
				}
				i = end
				if i < len(text) {
					i++
					line++
				}
				start = i
				continue
			}
		}
	ordinary:
		c := text[i]
		if c == '\n' {
			i++
			line++
			continue
		}
		if c >= utf8.RuneSelf {
			r, n := utf8.DecodeRuneInString(text[i:])
			if unicode.IsSpace(r) {
				i += n
				continue
			}
		}
		if c == ' ' || c == '\r' || c == '\t' || c == '\f' {
			i++
			continue
		}
		if strings.HasPrefix(text[i:], delim) {
			if !tsql && (!proc.body || proc.endAtSeparator(words)) {
				end := i
				if proc.body && len(words) > 1 && delim == ";" {
					end++
				}
				emit(end)
				if cursor >= 0 && (cursor < i+len(delim) || cursor == i+len(delim) && (cursor == len(text) || text[cursor] <= ' ')) && len(batches) > 0 {
					return batches[len(batches)-1:], nil
				}
				i += len(delim)
				start = i
				continue
			}
			words = append(words, ";")
			i += len(delim)
			continue
		}
		if (strings.HasPrefix(text[i:], "--") && (!mysql || i+2 == len(text) || text[i+2] <= ' ')) || (mysql && c == '#') {
			j := strings.IndexByte(text[i:], '\n')
			if j < 0 {
				i = len(text)
			} else {
				i += j
			}
			continue
		}
		if strings.HasPrefix(text[i:], "/*") {
			j, depth := i+2, 1
			for j < len(text) && depth > 0 {
				if strings.HasPrefix(text[j:], "*/") {
					depth--
					j += 2
				} else if (pg || tsql) && strings.HasPrefix(text[j:], "/*") {
					depth++
					j += 2
				} else {
					j++
				}
			}
			if depth > 0 {
				return nil, fmt.Errorf("第 %d 行 SQL 块注释未闭合", line)
			}
			if mysql && strings.HasPrefix(text[i:], "/*!") {
				mark(i)
				words = append(words, "EXECUTABLE_COMMENT")
			}
			line += strings.Count(text[i:j], "\n")
			i = j
			continue
		}
		mark(i)
		quoteIndex := i
		if native && (c == 'n' || c == 'N') && i+1 < len(text) {
			quoteIndex++
		}
		if native && (text[quoteIndex] == 'q' || text[quoteIndex] == 'Q') && quoteIndex+2 < len(text) && text[quoteIndex+1] == '\'' {
			close, width := utf8.DecodeRuneInString(text[quoteIndex+2:])
			switch close {
			case '[':
				close = ']'
			case '{':
				close = '}'
			case '(':
				close = ')'
			case '<':
				close = '>'
			}
			afterOpen := quoteIndex + 2 + width
			closing := string(close) + "'"
			end := strings.Index(text[afterOpen:], closing)
			if end < 0 {
				return nil, fmt.Errorf("第 %d 行 SQL 引号未闭合", line)
			}
			end += afterOpen + len(closing)
			line += strings.Count(text[i:end], "\n")
			i = end
			words = append(words, queryLiteral)
			followingQuotedBody = false
			continue
		}
		if c == '\'' || c == '"' || (mysql && c == '`') || (tsql && c == '[') {
			close := c
			if close == '[' {
				close = ']'
			}
			backslash := mysql && c != '`' || (pg && c == '\'' && i > 0 && (text[i-1] == 'e' || text[i-1] == 'E') && (i == 1 || !wordByte(text[i-2])))
			j := i + 1
			for ; j < len(text); j++ {
				if backslash && text[j] == '\\' && j+1 < len(text) {
					j++
					continue
				}
				if text[j] == close {
					if j+1 < len(text) && text[j+1] == close {
						j++
						continue
					}
					break
				}
			}
			if j >= len(text) {
				return nil, fmt.Errorf("第 %d 行 SQL 引号未闭合", line)
			}
			j++
			line += strings.Count(text[i:j], "\n")
			i = j
			token := queryIdentifier
			if c == '\'' {
				token = queryLiteral
			}
			if followingQuotedBody && token == queryLiteral {
				proc.body = false
			}
			words = append(words, token)
			followingQuotedBody = false
			continue
		}
		if pg && c == '$' && (i == 0 || !wordByte(text[i-1])) {
			j := i + 1
			for j < len(text) && wordByte(text[j]) {
				j++
			}
			if j < len(text) && text[j] == '$' {
				tag := text[i : j+1]
				end := strings.Index(text[j+1:], tag)
				if end < 0 {
					return nil, fmt.Errorf("第 %d 行 dollar-quote 未闭合", line)
				}
				end += j + 1 + len(tag)
				line += strings.Count(text[i:end], "\n")
				i = end
				if followingQuotedBody {
					proc.body = false
				}
				words = append(words, queryLiteral)
				followingQuotedBody = false
				continue
			}
		}
		if (tsql || mysql) && c == '@' || tsql && c == '#' {
			j := i + 1
			if j < len(text) && text[j] == c {
				j++
			}
			if j < len(text) && wordByte(text[j]) {
				for j < len(text) && wordByte(text[j]) {
					j++
				}
				words = append(words, queryIdentifier)
				i = j
				continue
			}
		}
		if wordByte(c) {
			j := i + 1
			for j < len(text) && (wordByte(text[j]) || text[j] == '$' || native && text[j] == '#') && !(delim != ";" && strings.HasPrefix(text[j:], delim)) {
				if text[j] >= utf8.RuneSelf {
					r, width := utf8.DecodeRuneInString(text[j:])
					if unicode.IsSpace(r) {
						break
					}
					j += width
				} else {
					j++
				}
			}
			word := strings.ToUpper(text[i:j])
			words = append(words, word)
			if native || pg {
				proc.word(words, word, native, plsql)
				followingQuotedBody = proc.body && proc.depth == 0 && (word == "AS" || word == "IS")
			}
			i = j
			continue
		}
		followingQuotedBody = false
		switch c {
		case '(', ')', ',', ';':
			words = append(words, string(c))
		}
		i++
	}
	emit(len(text))
	if len(batches) == 0 {
		return nil, fmt.Errorf("SQL 不能为空")
	}
	if cursor >= 0 {
		return batches[len(batches)-1:], nil
	}
	return batches, nil
}

const (
	queryLiteral    = "<literal>"
	queryIdentifier = "<identifier>"
)

func trimQuerySemicolons(words []string) []string {
	for len(words) > 0 && words[len(words)-1] == ";" {
		words = words[:len(words)-1]
	}
	return words
}

// Bare native routine bodies contain declarations and SQL terminated by ';'.
// The final END is distinguished from END IF/LOOP and nested BEGIN/CASE.
// Packages and local subprogram declarations use the native client's slash
// terminator, since a package can contain several independent method bodies.
type queryProcedure struct {
	body, slash, pendingEnd bool
	object                  string
	depth                   int
}

func routineHeader(words []string) string {
	if len(words) < 2 || len(words) > 7 || words[0] != "CREATE" {
		return ""
	}
	i := 1
	if words[i] == "OR" {
		if len(words) < 4 || words[2] != "REPLACE" {
			return ""
		}
		i = 3
	}
	if words[i] == "EDITIONABLE" || words[i] == "NONEDITIONABLE" {
		i++
	}
	if i >= len(words) {
		return ""
	}
	object := words[i]
	if object == "TYPE" && i+1 == len(words)-1 && words[i+1] == "BODY" {
		return "TYPE BODY"
	}
	if i != len(words)-1 {
		return ""
	}
	switch object {
	case "PROCEDURE", "FUNCTION", "TRIGGER", "PACKAGE", "TYPE":
		return object
	}
	return ""
}

func transactionBeginWord(word string) bool {
	switch word {
	case "WORK", "TRAN", "TRANSACTION", "ISOLATION", "READ", "DEFERRABLE", "NOT":
		return true
	}
	return false
}

func (p *queryProcedure) word(words []string, word string, native, plsql bool) {
	first := words[0]
	if first == "BEGIN" && len(words) == 2 && transactionBeginWord(word) {
		p.body = false
		p.depth = 0
		return
	}
	if !p.body {
		if header := routineHeader(words); header != "" && (header != "TYPE" || plsql) {
			p.object = header
			p.slash = header == "PACKAGE" || header == "TYPE BODY" || header == "TYPE"
			p.body = native && (plsql || p.slash)
		}
		if native && p.object != "" && (word == "BEGIN" || word == "DECLARE" || (p.object != "TRIGGER" && (word == "AS" || word == "IS"))) {
			p.body = true
		}
		if native && len(words) == 1 && (first == "BEGIN" || first == "DECLARE") {
			p.body = true
		}
		// SQL-standard PostgreSQL routines can use BEGIN ATOMIC bodies.
		if p.object != "" && word == "ATOMIC" && len(words) >= 2 && words[len(words)-2] == "BEGIN" && !p.body {
			p.body = true
			p.depth = 1
		}
	}
	// PostgreSQL-compatible products also use DECLARE name CURSOR as a
	// standalone SQL statement; Oracle-style blocks declare CURSOR name.
	if !plsql && p.body && first == "DECLARE" && word == "CURSOR" && len(words) > 2 && !slices.Contains(words, ";") {
		p.body = false
	}
	if p.body && p.object == "TRIGGER" && p.depth == 0 && (word == "CALL" || word == "EXECUTE") {
		p.body = false
	}
	if !p.body {
		return
	}
	if p.pendingEnd {
		p.pendingEnd = false
		switch word {
		case "IF", "LOOP", "WHILE", "REPEAT", "FOR":
			return
		case "CASE":
			if p.depth > 0 {
				p.depth--
			}
			return
		default:
			if p.depth > 0 {
				p.depth--
			}
		}
	}
	if p.depth == 0 && p.object != "" && (word == "FUNCTION" || word == "PROCEDURE") && routineHeader(words) == "" {
		p.slash = true
	}
	switch word {
	case "BEGIN", "CASE":
		p.depth++
	case "END":
		p.pendingEnd = true
	}
}

// A standalone BEGIN followed immediately by a semicolon opens a transaction.
// Preserve END's own semicolon for drivers that submit stored program text.
func (p *queryProcedure) endAtSeparator(words []string) bool {
	if len(words) == 1 && words[0] == "BEGIN" {
		return true
	}
	if p.pendingEnd {
		if p.depth > 0 {
			p.depth--
		}
		p.pendingEnd = false
		if p.depth == 0 && !p.slash {
			return true
		}
	}
	if p.depth == 0 && !p.slash && len(words) > 1 && words[len(words)-2] == "END" {
		return true
	}
	return false
}

func riskRank(risk string) int {
	switch risk {
	case "readonly":
		return 0
	case "write":
		return 1
	default:
		return 2
	}
}

func classifyBatch(words []string, dialect string) queryAnalysis {
	tsql := dialect == "sqlserver"
	if !tsql && (dialect != "mysql" || len(words) > 0 && words[0] == "CREATE" || !slices.Contains(words, ";")) {
		return classifyStatement(words)
	}
	// GO and custom MySQL delimiters each select one database batch. Classify each semicolon-delimited component
	// without splitting its server-side variable and transaction scope.
	var first queryAnalysis
	for start := 0; start < len(words); {
		n := slices.Index(words[start:], ";")
		if n < 0 {
			n = len(words) - start
		}
		part := words[start : start+n]
		if len(part) > 0 {
			a := classifyStatement(part)
			if first.StatementType == "" {
				first = a
			} else if riskRank(a.RiskLevel) > riskRank(first.RiskLevel) {
				first.RiskLevel = a.RiskLevel
			}
			first.ReturnsRows = first.ReturnsRows || a.ReturnsRows
			if !tsql {
				start += n + 1
				continue
			}
			// T-SQL also permits adjacent statements without semicolons.
			hasUpdateSet := false
			for _, w := range part {
				if w == "SET" && a.StatementType == "update" && !hasUpdateSet {
					hasUpdateSet = true
					continue
				}
				switch w {
				case "DROP", "ALTER", "CREATE", "TRUNCATE", "EXEC", "EXECUTE", "GRANT", "REVOKE", "DBCC", "USE", "SET", "DENY", "BACKUP", "RESTORE", "WAITFOR", "SHUTDOWN", "RECONFIGURE", "KILL", "BULK", "OPENROWSET", "OPENDATASOURCE":
					first.RiskLevel = "dangerous"
				case "SELECT", "OUTPUT":
					first.ReturnsRows = true
				default:
					if (writeKeywords[w] || transactionKeywords[w]) && first.RiskLevel == "readonly" {
						first.RiskLevel = "write"
					}
				}
			}
		}
		start += n + 1
	}
	if first.StatementType == "" {
		return queryAnalysis{StatementType: "sql", RiskLevel: "dangerous", ReturnsRows: true}
	}
	return first
}

func classifyStatement(words []string) queryAnalysis {
	if len(words) == 0 {
		return queryAnalysis{StatementType: "sql", RiskLevel: "dangerous", ReturnsRows: true}
	}
	first := words[0]
	final := 0
	cteWrites := false
	if first == "WITH" {
		depth := 0
		closed := false
		final = -1
		for i, w := range words[1:] {
			switch w {
			case "(":
				depth++
			case ")":
				if depth > 0 {
					depth--
					closed = depth == 0
				}
			default:
				if depth == 1 && writeKeywords[w] && words[i] == "(" {
					cteWrites = true
				}
				if depth == 0 && closed && (w == "SELECT" || w == "TABLE" || w == "VALUES" || writeKeywords[w]) {
					final = i + 1
				}
			}
			if final >= 0 {
				break
			}
		}
		if final < 0 {
			return queryAnalysis{StatementType: "with", RiskLevel: "dangerous", ReturnsRows: true}
		}
		first = words[final]
	}
	a := queryAnalysis{StatementType: strings.ToLower(first), RiskLevel: "dangerous"}
	switch {
	case readKeywords[first] || first == "VALUES" || first == "TABLE":
		a.RiskLevel = "readonly"
		a.ReturnsRows = true
	case writeKeywords[first]:
		a.RiskLevel = "write"
	case transactionKeywords[first] || first == "END" || first == "ABORT":
		a.RiskLevel = "write"
		if first == "BEGIN" && len(words) > 1 && !transactionBeginWord(words[1]) || first == "START" && (len(words) < 2 || words[1] != "TRANSACTION") {
			a.RiskLevel = "dangerous"
		}
	case first == "CALL" || first == "EXEC" || first == "EXECUTE":
		a.ReturnsRows = true
	}
	depth := 0
	for i, w := range words[final:] {
		switch w {
		case "(":
			depth++
		case ")":
			depth--
		}
		if depth == 0 && writeKeywords[first] && (w == "RETURNING" || w == "OUTPUT") {
			a.ReturnsRows = true
		}
		if w == "INTO" && first == "SELECT" {
			a.RiskLevel = "dangerous"
		}
		if a.RiskLevel == "readonly" {
			lock := w == "FOR" && i+final+1 < len(words) && slices.Contains([]string{"UPDATE", "SHARE", "NO", "KEY"}, words[i+final+1])
			if lock || cteWrites || first == "EXPLAIN" && writeKeywords[w] {
				a.RiskLevel = "write"
			}
		}
	}
	if slices.Contains(words, "EXECUTABLE_COMMENT") {
		a.RiskLevel = "dangerous"
	}
	return a
}

func queryBatches(text, dialect, mode string, cursor int) ([]queryBatch, error) {
	switch mode {
	case "script", "selection":
		return splitQueryScript(text, dialect)
	case "current":
		// CodeMirror indexes UTF-16 code units, even though Go slices UTF-8 bytes.
		index := 0
		for cursor > 0 && index < len(text) {
			r, n := utf8.DecodeRuneInString(text[index:])
			cursor--
			if r > 0xffff {
				cursor--
			}
			index += n
		}
		return scanQueryScript(text, dialect, index)
	default:
		return nil, fmt.Errorf("无效的执行方式")
	}
}

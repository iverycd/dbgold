package source

// RestrictSQLServerMySQLAssessmentScope narrows the preflight snapshot only
// when every remaining name still identifies its original physical table.
// An unbound reader's parameterless catalog calls would list the whole DB.
func (r *SQLServerMySQLReader) RestrictSQLServerMySQLAssessmentScope(tables []string) bool {
	s := r.scope
	if s == nil || len(tables) == 0 {
		return false
	}
	for _, name := range tables {
		t := s.tables[name]
		if t == nil || t.err != nil || s.byID[t.id] != t {
			return false
		}
	}
	r.RestrictSQLServerMySQLScope(tables)
	return true
}

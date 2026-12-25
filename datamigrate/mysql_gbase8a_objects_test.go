package datamigrate

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGBase8aObjectRelocation(t *testing.T) {
	view := &gbase8aObject{ref: ObjectRef{Kind: "view", Name: "v"}, source: "CREATE ALGORITHM=UNDEFINED DEFINER=`user`@`%` SQL SECURITY DEFINER VIEW `v` AS SELECT `src`.`orders`.`id` AS id, 'src.orders' AS note FROM `src`.`orders`"}
	sql, err := compileGBase8aObject(view, "src", "t`gt", "v")
	require.NoError(t, err)
	require.Contains(t, sql, "CREATE VIEW `t``gt`.`v` AS SELECT")
	require.Contains(t, sql, "'src.orders'")
	require.Contains(t, sql, "FROM `t``gt`.`orders`")
	require.NotContains(t, sql, "DEFINER")
	require.Equal(t, []ObjectRef{{Kind: "view", Name: "orders"}}, view.refs)

	fn := &gbase8aObject{ref: ObjectRef{Kind: "function", Name: "inc"}, source: "CREATE DEFINER=`u`@`%` FUNCTION `inc`(n int) RETURNS int DETERMINISTIC SQL SECURITY DEFINER RETURN n+1"}
	sql, err = compileGBase8aObject(fn, "src", "dst", "inc")
	require.NoError(t, err)
	require.Contains(t, sql, "SQL SECURITY INVOKER RETURN")
	require.NotContains(t, sql, "DEFINER")
	require.Empty(t, fn.refs)

	proc := &gbase8aObject{ref: ObjectRef{Kind: "procedure", Name: "p"}, source: "CREATE PROCEDURE `p`(IN n int) BEGIN INSERT INTO src.orders(id) VALUES (src.inc(n)); END"}
	sql, err = compileGBase8aObject(proc, "src", "dst", "p")
	require.NoError(t, err)
	require.Contains(t, sql, "INSERT INTO `dst`.`orders`")
	require.ElementsMatch(t, []ObjectRef{{Kind: "view", Name: "orders"}, {Kind: "function", Name: "inc"}}, proc.refs)
}

func TestGBase8aRejectsAmbiguousObjects(t *testing.T) {
	for _, tc := range []struct{ kind, ddl string }{
		{"view", "CREATE VIEW v AS SELECT * FROM elsewhere.orders"},
		{"view", "CREATE VIEW v AS SELECT * FROM orders WITH CHECK OPTION"},
		{"view", "CREATE VIEW wrong AS SELECT 1"},
		{"view", "CREATE VIEW v AS SELECT @n"},
		{"view", "CREATE VIEW v AS SELECT 1; DROP TABLE orders"},
		{"procedure", "CREATE PROCEDURE `v`() BEGIN SELECT n; SELECT 2; END"},
		{"procedure", "CREATE PROCEDURE `v`() DELETE FROM orders"},
		{"procedure", "CREATE PROCEDURE `v`() BEGIN PREPARE s FROM 'SELECT 1'; EXECUTE s; END"},
		{"function", "CREATE FUNCTION `v`() RETURNS INT RETURN 1; DROP TABLE orders"},
	} {
		o := &gbase8aObject{ref: ObjectRef{Kind: tc.kind, Name: "v"}, source: tc.ddl}
		stmt, err := compileGBase8aObject(o, "src", "dst", "v")
		require.Error(t, err, tc.ddl)
		require.Empty(t, stmt)
		require.Equal(t, tc.ddl, o.source)
	}
}

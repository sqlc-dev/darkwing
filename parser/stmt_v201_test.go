// stmt_v201_test.go: syntax added or changed by the DuckDB v2.0.1 pin.
// Every verdict and message was checked against the pinned v2.0.1 CLI.
package parser

import (
	"testing"

	"github.com/sqlc-dev/darkwing/ast"
)

func TestErrorsV201(t *testing.T) {
	tests := []struct{ sql, msg string }{
		{"SELECT 'a' SIMILAR TO 'b' ESCAPE 'c'", "ESCAPE clause is not supported with SIMILAR TO and regular expression match operators"},
		{"SELECT 'a' ~ 'b' ESCAPE 'c'", "ESCAPE clause is not supported with SIMILAR TO and regular expression match operators"},
		{"SELECT * FROM range(10) TABLESAMPLE bernoulli(10%) REPEATABLE (9223372036854775808)", "REPEATABLE seed 9223372036854775808 is out of range, the maximum is 9223372036854775807"},
		{"SELECT * FROM range(10) USING SAMPLE 10% (bernoulli, 9223372036854775808)", "REPEATABLE seed 9223372036854775808 is out of range, the maximum is 9223372036854775807"},
	}
	for _, tt := range tests {
		if msg := parseErr(t, tt.sql); msg != "Parser Error: "+tt.msg && msg != tt.msg {
			t.Errorf("Parse(%q): message = %q, want %q", tt.sql, msg, tt.msg)
		}
	}
}

func TestAcceptsV201(t *testing.T) {
	for _, sql := range []string{
		"SET LOCAL TIME ZONE 'UTC'", // NotImplemented post-parse
		"SET SESSION TIME ZONE 'UTC'",
		"RESET TIME ZONE",
		"RESET SESSION TIME ZONE",
		"SELECT * FROM (a JOIN b USING (x))",
		"DROP INDEX a.b.c.d",
		"SELECT list_transform([1], x -> x + 1)", // Binder rejects the deprecated arrow
		"SELECT x -> 'a' ->> 'b' FROM t",
	} {
		parseOne(t, sql)
	}
}

func TestShapesV201(t *testing.T) {
	idx := createInfo[*ast.CreateIndexInfo](t, "CREATE INDEX CONCURRENTLY i ON t (a)")
	if !idx.Concurrently {
		t.Errorf("CONCURRENTLY not recorded: %+v", idx)
	}
	set := parseAs[*ast.SetStatement](t, "SET SESSION TIME ZONE 'UTC'")
	if set.Name != "timezone" || set.Scope != ast.SetScopeSession {
		t.Errorf("set = %+v", set)
	}
	reset := parseAs[*ast.ResetStatement](t, "RESET SESSION TIME ZONE")
	if reset.Name != "timezone" || reset.Scope != ast.SetScopeSession {
		t.Errorf("reset = %+v", reset)
	}
}

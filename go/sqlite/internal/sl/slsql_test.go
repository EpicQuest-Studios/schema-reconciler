package sl

import "testing"

func TestReplaceNamespaceRefsKeepsDotAndLiterals(t *testing.T) {
	in := "SELECT 'main.not_sql', main.a, `main`.b FROM main.t"
	want := "SELECT 'main.not_sql', ${namespace}.a, ${namespace}.b FROM ${namespace}.t"
	if got := ReplaceNamespaceRefs(in, "main"); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestScriptCheckAcceptsConcreteScratchNamespace(t *testing.T) {
	if r := CheckScript("CREATE TABLE s.users(id integer)", "s"); !r.Valid {
		t.Fatal(r.Message)
	}
	if r := CheckScript("CREATE TABLE other.users(id integer)", "s"); r.Valid {
		t.Fatal("foreign qualifier accepted")
	}
}

package main

import "testing"

func TestDiagnosticsParams(t *testing.T) {
	params, err := diagnosticsParams([]string{"diagnostics", "mac2020"})
	if err != nil || len(params) != 0 {
		t.Fatal(params, err)
	}
	params, err = diagnosticsParams([]string{"diagnostics", "mac2020", "--peer", "mac2018"})
	if err != nil || params["peer"] != "mac2018" {
		t.Fatal(params, err)
	}
	params, err = diagnosticsParams([]string{"diagnostics", "ubuntu", "--health"})
	if err != nil || len(params) != 1 || params["health"] != true {
		t.Fatal(params, err)
	}
	for _, args := range [][]string{{"diagnostics"}, {"diagnostics", "--peer", "x"}, {"diagnostics", "node", "extra"}} {
		if _, err := diagnosticsParams(args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

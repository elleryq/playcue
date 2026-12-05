package storetest

import "testing"

func TestReplaceDatabase(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"postgres://u:p@db:5432/base?sslmode=disable", "postgres://u:p@db:5432/x?sslmode=disable"},
		{"postgresql://u@db/base", "postgresql://u@db/x"},
		{"postgres://u@db", "postgres://u@db/x"},
		{"host=db user=u dbname=base", "host=db user=u dbname=base dbname=x"},
	}
	for _, tt := range tests {
		got, err := replaceDatabase(tt.in, "x")
		if err != nil {
			t.Fatalf("replaceDatabase(%q): %v", tt.in, err)
		}
		if got != tt.want {
			t.Errorf("replaceDatabase(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

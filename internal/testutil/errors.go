// Package testutil contains assertions shared by TRACE tests.
package testutil

import "testing"

// NoError stops the test at the caller when an operation fails.
func NoError(t testing.TB, err error) {
	if err != nil {
		t.Helper()
		t.Fatal(err)
	}
}

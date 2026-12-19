package security

import (
	"archive/zip"
	"bytes"
	"testing"
)

func TestValidateZipBytes(t *testing.T) {
	t.Run("accepts valid archive", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, _ := zw.Create("main.cpp")
		_, _ = w.Write([]byte("int main() { return 0; }"))
		_ = zw.Close()
		if err := ValidateZipBytes(buf.Bytes()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects path traversal", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, _ := zw.Create("../../etc/passwd")
		_, _ = w.Write([]byte("evil"))
		_ = zw.Close()
		if err := ValidateZipBytes(buf.Bytes()); err == nil {
			t.Fatal("expected path traversal rejection")
		}
	})
}

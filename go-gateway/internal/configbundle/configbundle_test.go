package configbundle

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestEncryptDecryptRoundTrip(t *testing.T) {
	files := map[string]string{
		"providers.yaml": "providers:\n  - name: glm\n    type: openai\n",
		".env":           "GLM_API_KEY=sk-secret-value-0123456789\n",
		"empty.txt":      "",
	}
	exportedAt := time.Date(2026, 12, 5, 7, 40, 0, 0, time.UTC)
	encrypted, err := Encrypt(files, exportedAt, "正确的口令 correct-horse")
	if err != nil {
		t.Fatal(err)
	}
	if len(encrypted) <= headerLen+nonceLength {
		t.Fatalf("bundle too short: %d bytes", len(encrypted))
	}
	if !bytes.HasPrefix(encrypted, magic) || encrypted[5] != FormatVersion {
		t.Fatalf("unexpected header: %x", encrypted[:8])
	}
	// 明文与口令都不能出现在密文里。
	for _, secret := range []string{"sk-secret-value-0123456789", "providers.yaml", "correct-horse", "正确的口令"} {
		if bytes.Contains(encrypted, []byte(secret)) {
			t.Fatalf("bundle leaks %q", secret)
		}
	}
	got, err := Decrypt(encrypted, "正确的口令 correct-horse")
	if err != nil {
		t.Fatal(err)
	}
	if !got.ExportedAt.Equal(exportedAt) {
		t.Fatalf("exported_at = %v, want %v", got.ExportedAt, exportedAt)
	}
	if len(got.Files) != len(files) {
		t.Fatalf("files = %v", got.Files)
	}
	for name, want := range files {
		if got.Files[name] != want {
			t.Fatalf("file %s = %q, want %q", name, got.Files[name], want)
		}
	}
}

func TestDecryptRejectsWrongPassphraseAndTampering(t *testing.T) {
	encrypted, err := Encrypt(map[string]string{"providers.yaml": "providers: []"}, time.Now(), "right-passphrase")
	if err != nil {
		t.Fatal(err)
	}
	flip := func(i int) []byte {
		copied := append([]byte(nil), encrypted...)
		copied[i] ^= 0x01
		return copied
	}
	cases := map[string][]byte{
		"garbage":             []byte("not a bundle at all, definitely long enough to pass the length check"),
		"truncated":           encrypted[:headerLen+nonceLength+3],
		"empty":               nil,
		"bad magic":           flip(0),
		"tampered salt":       flip(6),
		"tampered nonce":      flip(headerLen),
		"tampered ciphertext": flip(len(encrypted) - 1),
	}
	for name, data := range cases {
		if _, err := Decrypt(data, "right-passphrase"); !errors.Is(err, ErrDecrypt) {
			t.Fatalf("%s: err = %v, want ErrDecrypt", name, err)
		}
	}
	if _, err := Decrypt(encrypted, "wrong-passphrase"); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong passphrase: err = %v, want ErrDecrypt", err)
	}
	// 版本号与 scrypt 成本是明文头的一部分，改动它们报出明确原因，而不是被当作
	// 口令错误。
	if _, err := Decrypt(flip(5), "right-passphrase"); err == nil || !strings.Contains(err.Error(), "unsupported config bundle version") {
		t.Fatalf("version change: err = %v", err)
	}
	if _, err := Decrypt(flip(headerLen-1), "right-passphrase"); err == nil || !strings.Contains(err.Error(), "scrypt cost") {
		t.Fatalf("scrypt cost change: err = %v", err)
	}
}

func TestEmptyPassphraseIsRefused(t *testing.T) {
	if _, err := Encrypt(map[string]string{"a": "b"}, time.Now(), ""); err == nil {
		t.Fatal("Encrypt accepted an empty passphrase")
	}
	encrypted, err := Encrypt(map[string]string{"a": "b"}, time.Now(), "some-passphrase")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decrypt(encrypted, ""); err == nil {
		t.Fatal("Decrypt accepted an empty passphrase")
	}
}

func TestLargeBundleAndEmptyFiles(t *testing.T) {
	big := strings.Repeat("x", 1<<20)
	encrypted, err := Encrypt(map[string]string{"big": big}, time.Now(), "some-passphrase")
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decrypt(encrypted, "some-passphrase")
	if err != nil {
		t.Fatal(err)
	}
	if got.Files["big"] != big {
		t.Fatal("large file did not survive the round trip")
	}
	encrypted, err = Encrypt(map[string]string{}, time.Now(), "some-passphrase")
	if err != nil {
		t.Fatal(err)
	}
	if got, err = Decrypt(encrypted, "some-passphrase"); err != nil || len(got.Files) != 0 {
		t.Fatalf("empty bundle: %v, %v", got.Files, err)
	}
}

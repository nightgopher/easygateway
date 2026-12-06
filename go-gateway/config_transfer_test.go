package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joho/godotenv"
	"github.com/nightgopher/easygateway/internal/configbundle"
)

const transferTestYAML = `providers:
  - name: glm
    type: openai
    url: https://transfer.invalid/v1/chat/completions
    api_key_env: TRANSFER_TEST_GLM_KEY
    models:
      - id: glm-x
        capabilities: [text, streaming]
chains:
  coding: [glm-x]
profiles:
  省钱:
    coding: [glm-x]
`

const (
	transferTestEnv     = "EASYGATEWAY_MASTER_KEY=source-master-key\nTRANSFER_TEST_GLM_KEY=sk-source-value-123\n"
	transferPassphrase  = "a-test-passphrase"
	transferSecretValue = "sk-source-value-123"
)

func writeTransferFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func transferSetup(t *testing.T) (src, dst, bundle string) {
	t.Helper()
	t.Setenv(configPassphraseEnv, "")
	if _, defined := os.LookupEnv("TRANSFER_TEST_GLM_KEY"); defined {
		t.Fatalf("TRANSFER_TEST_GLM_KEY is defined in the process environment")
	}
	root := t.TempDir()
	src, dst, bundle = filepath.Join(root, "src"), filepath.Join(root, "dst"), filepath.Join(root, "config.egcfg")
	writeTransferFile(t, filepath.Join(src, "providers.yaml"), transferTestYAML, 0o644)
	writeTransferFile(t, filepath.Join(src, ".env"), transferTestEnv, 0o600)
	return src, dst, bundle
}

func exportTransferBundle(t *testing.T, src, bundle string) string {
	t.Helper()
	var out strings.Builder
	if err := configExportCommand([]string{"--dir", src, "--out", bundle, "--passphrase-stdin"}, strings.NewReader(transferPassphrase+"\n"), &out); err != nil {
		t.Fatalf("export: %v", err)
	}
	return out.String()
}

func parseTransferEnv(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	values, err := godotenv.Parse(strings.NewReader(string(data)))
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return values
}

func assertNoSecrets(t *testing.T, label, output string) {
	t.Helper()
	for _, secret := range []string{transferSecretValue, "source-master-key", transferPassphrase} {
		if strings.Contains(output, secret) {
			t.Fatalf("%s leaks %q:\n%s", label, secret, output)
		}
	}
}

func TestConfigExportAndImportRoundTrip(t *testing.T) {
	src, dst, bundle := transferSetup(t)

	_ = exportTransferBundle(t, src, bundle)
	info, err := os.Stat(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("bundle mode = %v, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	assertNoSecrets(t, "bundle", string(raw))

	// dry-run：只给摘要，不动任何文件，输出里只有变量名。
	var out strings.Builder
	if err := configImportCommand([]string{bundle, "--dir", dst, "--dry-run", "--passphrase-stdin"}, strings.NewReader(transferPassphrase+"\n"), &out); err != nil {
		t.Fatalf("dry-run import: %v", err)
	}
	assertNoSecrets(t, "dry-run output", out.String())
	for _, want := range []string{"provider glm", "链 coding: glm-x", "方案 省钱", "+ TRANSFER_TEST_GLM_KEY", "dry-run：未修改任何文件"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("dry-run output lacks %q:\n%s", want, out.String())
		}
	}
	if entries, err := os.ReadDir(dst); err == nil && len(entries) != 0 {
		t.Fatalf("dry-run wrote files: %v", entries)
	}

	out.Reset()
	if err := configImportCommand([]string{bundle, "--dir", dst, "--passphrase-stdin"}, strings.NewReader(transferPassphrase+"\n"), &out); err != nil {
		t.Fatalf("import: %v", err)
	}
	assertNoSecrets(t, "import output", out.String())
	importedYAML, err := os.ReadFile(filepath.Join(dst, "providers.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(importedYAML) != transferTestYAML {
		t.Fatalf("providers.yaml changed during transfer:\n%s", importedYAML)
	}
	envInfo, err := os.Stat(filepath.Join(dst, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if envInfo.Mode().Perm() != 0o600 {
		t.Fatalf(".env mode = %v, want 0600", envInfo.Mode().Perm())
	}
	env := parseTransferEnv(t, filepath.Join(dst, ".env"))
	if env["EASYGATEWAY_MASTER_KEY"] != "source-master-key" || env["TRANSFER_TEST_GLM_KEY"] != transferSecretValue {
		t.Fatalf("imported .env = %v (names only: %v)", env, sortedKeys(env))
	}
}

// 合并模式：目标机器已有的变量一律保留，只补充缺的。master key 之类的启动项每台
// 机器各不相同，绝不能被别的机器的 .env 覆盖。
func TestConfigImportMergeKeepsLocalValues(t *testing.T) {
	src, dst, bundle := transferSetup(t)
	exportTransferBundle(t, src, bundle)
	const oldYAML, localEnv = "providers: []\n", "# 本机配置\nEASYGATEWAY_MASTER_KEY=local-master-key\nPORT=4002\n"
	writeTransferFile(t, filepath.Join(dst, "providers.yaml"), oldYAML, 0o644)
	writeTransferFile(t, filepath.Join(dst, ".env"), localEnv, 0o644)

	var out strings.Builder
	if err := configImportCommand([]string{bundle, "--dir", dst, "--passphrase-stdin"}, strings.NewReader(transferPassphrase+"\n"), &out); err != nil {
		t.Fatalf("import: %v", err)
	}
	assertNoSecrets(t, "import output", out.String())
	if !strings.Contains(out.String(), "新增 1 个变量，保留本机已有的 2 个") {
		t.Fatalf("merge summary missing:\n%s", out.String())
	}
	env := parseTransferEnv(t, filepath.Join(dst, ".env"))
	if env["EASYGATEWAY_MASTER_KEY"] != "local-master-key" || env["PORT"] != "4002" {
		t.Fatalf("local startup values were overwritten (names: %v)", sortedKeys(env))
	}
	if env["TRANSFER_TEST_GLM_KEY"] != transferSecretValue {
		t.Fatal("missing provider key was not added")
	}
	localText, err := os.ReadFile(filepath.Join(dst, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(localText), localEnv) {
		t.Fatalf("local .env content was not kept:\n%s", localText)
	}
	info, err := os.Stat(filepath.Join(dst, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf(".env mode = %v, want 0600 (secrets)", info.Mode().Perm())
	}

	// 被替换的文件都留了备份，备份权限收紧到本人可读。
	for name, want := range map[string]string{"providers.yaml": oldYAML, ".env": localEnv} {
		backups, err := filepath.Glob(filepath.Join(dst, name+".pre-import-*.bak"))
		if err != nil || len(backups) != 1 {
			t.Fatalf("backups for %s: %v, %v", name, backups, err)
		}
		if info, err := os.Stat(backups[0]); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("backup %s mode: %v, %v", backups[0], info, err)
		}
		got, err := os.ReadFile(backups[0])
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("backup %s content mismatch", backups[0])
		}
	}
}

func TestConfigImportReplaceAndSkipEnvModes(t *testing.T) {
	src, dst, bundle := transferSetup(t)
	exportTransferBundle(t, src, bundle)
	const localEnv = "EASYGATEWAY_MASTER_KEY=local-master-key\nTRANSFER_TEST_GLM_KEY=sk-local-glm-value\n"
	writeTransferFile(t, filepath.Join(dst, ".env"), localEnv, 0o600)

	var out strings.Builder
	if err := configImportCommand([]string{bundle, "--dir", dst, "--env", "replace", "--passphrase-stdin"}, strings.NewReader(transferPassphrase+"\n"), &out); err != nil {
		t.Fatalf("replace import: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != transferTestEnv {
		t.Fatalf("replace mode did not swap .env:\n%s", got)
	}

	// skip：.env 原样保留，只要本机已经有 provider 需要的 key 就能通过预检。
	writeTransferFile(t, filepath.Join(dst, ".env"), localEnv, 0o600)
	out.Reset()
	if err := configImportCommand([]string{bundle, "--dir", dst, "--env", "skip", "--passphrase-stdin"}, strings.NewReader(transferPassphrase+"\n"), &out); err != nil {
		t.Fatalf("skip import: %v", err)
	}
	if got, err = os.ReadFile(filepath.Join(dst, ".env")); err != nil || string(got) != localEnv {
		t.Fatalf("skip mode modified .env: %v", err)
	}
	if strings.Contains(out.String(), "sk-local-glm-value") {
		t.Fatalf("skip import leaks local key:\n%s", out.String())
	}
}

// 任何预检失败都必须在写文件之前停下。
func TestConfigImportFailuresWriteNothing(t *testing.T) {
	src, dst, bundle := transferSetup(t)
	exportTransferBundle(t, src, bundle)
	const oldYAML, localEnv = "providers: []\n", "EASYGATEWAY_MASTER_KEY=local-master-key\n"
	writeTransferFile(t, filepath.Join(dst, "providers.yaml"), oldYAML, 0o644)
	writeTransferFile(t, filepath.Join(dst, ".env"), localEnv, 0o600)
	unchanged := func() {
		t.Helper()
		if got, err := os.ReadFile(filepath.Join(dst, "providers.yaml")); err != nil || string(got) != oldYAML {
			t.Fatalf("providers.yaml was modified: %v", err)
		}
		if got, err := os.ReadFile(filepath.Join(dst, ".env")); err != nil || string(got) != localEnv {
			t.Fatalf(".env was modified: %v", err)
		}
	}

	// 口令错误。
	var out strings.Builder
	if err := configImportCommand([]string{bundle, "--dir", dst, "--passphrase-stdin"}, strings.NewReader("wrong-passphrase\n"), &out); err == nil {
		t.Fatal("wrong passphrase accepted")
	}
	unchanged()

	// skip 模式下本机 .env 缺 provider 的 key：预检失败。
	out.Reset()
	if err := configImportCommand([]string{bundle, "--dir", dst, "--env", "skip", "--passphrase-stdin"}, strings.NewReader(transferPassphrase+"\n"), &out); err == nil || !strings.Contains(err.Error(), "nothing was written") {
		t.Fatalf("missing local key in skip mode: %v", err)
	}
	assertNoSecrets(t, "failed import output", out.String())
	unchanged()

	// 包里的 providers.yaml 本身是坏的。
	broken := filepath.Join(t.TempDir(), "broken.egcfg")
	encrypted, err := configbundle.Encrypt(map[string]string{"providers.yaml": "providers: [ { broken", ".env": transferTestEnv}, time.Now(), transferPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	writeTransferFile(t, broken, string(encrypted), 0o600)
	out.Reset()
	if err := configImportCommand([]string{broken, "--dir", dst, "--passphrase-stdin"}, strings.NewReader(transferPassphrase+"\n"), &out); err == nil {
		t.Fatal("broken bundle accepted")
	}
	unchanged()

	// 没给口令。
	if err := configImportCommand([]string{bundle, "--dir", dst}, strings.NewReader(""), &out); err == nil || !strings.Contains(err.Error(), configPassphraseEnv) {
		t.Fatalf("missing passphrase: %v", err)
	}
	if err := configExportCommand([]string{"--dir", src, "--out", filepath.Join(t.TempDir(), "x.egcfg")}, strings.NewReader(""), &out); err == nil {
		t.Fatal("export without a passphrase accepted")
	}
	unchanged()
}

func TestConfigExportRefusesToOverwriteOrShipBrokenConfig(t *testing.T) {
	src, _, bundle := transferSetup(t)
	exportTransferBundle(t, src, bundle)
	before, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := configExportCommand([]string{"--dir", src, "--out", bundle, "--passphrase-stdin"}, strings.NewReader(transferPassphrase+"\n"), &out); err == nil {
		t.Fatal("export overwrote an existing file")
	}
	if after, err := os.ReadFile(bundle); err != nil || string(after) != string(before) {
		t.Fatalf("existing bundle was modified: %v", err)
	}

	brokenDir := t.TempDir()
	writeTransferFile(t, filepath.Join(brokenDir, "providers.yaml"), "providers: [", 0o644)
	out.Reset()
	if err := configExportCommand([]string{"--dir", brokenDir, "--out", filepath.Join(t.TempDir(), "y.egcfg"), "--passphrase-stdin"}, strings.NewReader(transferPassphrase+"\n"), &out); err == nil {
		t.Fatal("export shipped an invalid providers.yaml")
	}
	if err := configExportCommand([]string{"--dir", filepath.Join(t.TempDir(), "missing"), "--out", filepath.Join(t.TempDir(), "z.egcfg"), "--passphrase-stdin"}, strings.NewReader(transferPassphrase+"\n"), &out); err == nil {
		t.Fatal("export succeeded without providers.yaml")
	}
}

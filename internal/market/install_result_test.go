package market

import (
	"io"
	"strings"
	"testing"

	"github.com/CiBeDerORG/EasyHostAgent/internal/bundles"
)

func TestDecodeInstallResult(t *testing.T) {
	valid := `{"auth":{"provider":"dsh-webui-auth","state":"pending_setup","setup_token":"fixture-only"},"access_url":"http://192.0.2.10:3080/","setup_url":"http://192.0.2.10:3080/dsh-webui-auth/login"}`
	got, err := decodeInstallResult([]byte(valid))
	if err != nil || got.Auth.SetupToken != "fixture-only" {
		t.Fatal("有效初始化结果未通过")
	}
	initialized := `{"auth":{"provider":"dsh-webui-auth","state":"initialized"},"access_url":"http://192.0.2.10:3080/"}`
	if got, err := decodeInstallResult([]byte(initialized)); err != nil || got.Auth.SetupToken != "" {
		t.Fatal("已初始化状态错误")
	}
	for _, raw := range []string{
		"", valid + "{}", strings.Repeat("x", maxInstallResult+1),
		strings.Replace(valid, "fixture-only", "", 1),
		strings.Replace(valid, "fixture-only", `bad\nvalue`, 1),
		strings.Replace(valid, "pending_setup", "initialized", 1),
		strings.Replace(valid, "pending_setup", "unknown", 1),
		strings.Replace(valid, "http://192.0.2.10:3080/dsh-webui-auth/login", "https://other.example/login", 1),
		strings.Replace(valid, "http://192.0.2.10:3080/dsh-webui-auth/login", "http://192.0.2.10:3080/login?token=secret", 1),
		strings.Replace(valid, "http://192.0.2.10:3080/", "http://user:pass@192.0.2.10:3080/", 1),
		strings.Replace(valid, `"provider":`, `"extra":"fixture-only","provider":`, 1),
	} {
		if result, err := decodeInstallResult([]byte(raw)); err == nil || result.Auth.SetupToken != "" || strings.Contains(err.Error(), "fixture-only") {
			t.Fatal("异常结果未安全拒绝")
		}
	}
}

func TestResultOutputLimit(t *testing.T) {
	var out resultOutput
	if _, err := out.Write(make([]byte, maxInstallResult)); err != nil {
		t.Fatal(err)
	}
	if _, err := out.Write([]byte("x")); err == nil || out.Len() != maxInstallResult {
		t.Fatal("输出未受限")
	}
	var copied resultOutput
	if _, err := io.Copy(&copied, strings.NewReader(strings.Repeat("x", maxInstallResult+1))); err == nil || copied.Len() > maxInstallResult {
		t.Fatal("流式复制绕过输出上限")
	}
}

func TestResultScriptMustBeDeclared(t *testing.T) {
	path := "demo/deploy/get-install-result.sh"
	info := bundles.CandidateInfo{ApplicationID: "demo"}
	files := map[string][]byte{path: []byte("fixture")}
	if resultScriptDeclared(info, files) {
		t.Fatal("未声明脚本被接受")
	}
	info.Files = []bundles.CandidateFile{{Source: path, Destination: path, Mode: "0644"}}
	if resultScriptDeclared(info, files) {
		t.Fatal("非执行脚本被接受")
	}
	info.Files[0].Mode = "0755"
	if !resultScriptDeclared(info, files) {
		t.Fatal("有效声明被拒绝")
	}
	info.Files[0].Source = "other/deploy/get-install-result.sh"
	if resultScriptDeclared(info, files) {
		t.Fatal("跨应用脚本被接受")
	}
}

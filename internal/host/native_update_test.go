package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func nativeUpdateFixture(t *testing.T) (string, string, string, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "software")
	for _, dir := range []string{
		root, filepath.Join(root, "easyhostagent", "deploy"),
		filepath.Join(root, "easyhostagent", "native", "scripts"),
		filepath.Join(root, "deploy", "lib"),
	} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{
		"easyhostagent/deploy/install.sh",
		"easyhostagent/deploy/update.sh",
		"easyhostagent/deploy/config.sh",
		"easyhostagent/native/scripts/install.sh",
		"deploy/lib/release-sources.sh",
		"deploy/.env",
	} {
		target := filepath.Join(root, name)
		if err := os.WriteFile(target, []byte("test\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// 生产路径 marker 由安装器保证，此单元测试不会更改系统文件；
	// 通过内部检查辅助函数验证本地路径权限及命令调度。
	runner := filepath.Join(t.TempDir(), "systemd-run")
	result := filepath.Join(t.TempDir(), "arguments")
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + result + "'\n"
	if err := os.WriteFile(runner, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "managed-by-installer")
	if err := os.WriteFile(marker, []byte("managed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return root, runner, result, marker
}

func TestNativeUpdateRejectsInvalidAction(t *testing.T) {
	root, runner, _, marker := nativeUpdateFixture(t)
	for _, action := range []string{"", "uninstall", "restart", "update;rm -rf"} {
		if err := queueNativeUpdate(context.Background(), root, "linux", action, runner, marker, uint32(os.Geteuid())); !errors.Is(err, ErrNativeUpdateUnavailable) {
			t.Fatalf("非法更新操作未拒绝: %s %v", action, err)
		}
	}
}

func TestNativeUpdateRejectsUnsafeScript(t *testing.T) {
	root, runner, _, marker := nativeUpdateFixture(t)
	script := filepath.Join(root, "easyhostagent", "deploy", "update.sh")
	if err := os.Remove(script); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/tmp/untrusted.sh", script); err != nil {
		t.Fatal(err)
	}
	if err := queueNativeUpdate(context.Background(), root, "linux", "update", runner, marker, uint32(os.Geteuid())); !errors.Is(err, ErrNativeUpdateUnavailable) {
		t.Fatalf("脚本符号链接必须拒绝: %v", err)
	}
	if err := validateNativePath(filepath.Join(root, "deploy", ".env"), false, root, "linux", uint32(os.Geteuid())+1); !errors.Is(err, ErrNativeUpdateUnavailable) {
		t.Fatal("运行配置文件所有者不可信也必须拒绝")
	}
}

func TestNativeUpdateQueuesDetachedSystemdJob(t *testing.T) {
	root, runner, result, marker := nativeUpdateFixture(t)
	systemctlLog := filepath.Join(filepath.Dir(runner), "systemctl.log")
	systemctl := filepath.Join(filepath.Dir(runner), "systemctl")
	systemctlBody := "#!/bin/sh\\nprintf '%s\\\\n' \\"$*\\" >> '" + systemctlLog + "'\\n"
	if err := os.WriteFile(systemctl, []byte(systemctlBody), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(systemctl)+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tc := range []struct {
		action string
		script string
	}{
		{"update", "update.sh"},
		{"force-update", "install.sh"},
	} {
		if err := os.Remove(result); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := queueNativeUpdate(context.Background(), root, "linux", tc.action, runner, marker, uint32(os.Geteuid())); err != nil {
			t.Fatalf("%s 调度失败: %v", tc.action, err)
		}
		raw, err := os.ReadFile(result)
		if err != nil {
			t.Fatal(err)
		}
		out := string(raw)
		for _, must := range []string{"--on-active=5s", "--unit=easyhostagent-self-update",
			"/bin/bash", filepath.Join(root, "easyhostagent", "deploy", tc.script)} {
			if !strings.Contains(out, must) {
				t.Fatalf("%s 没有正确生成独立任务参数: %s", tc.action, out)
			}
		}
		if tc.action == "force-update" && !strings.Contains(out, "force-update") {
			t.Fatalf("强制更新未忽略本地缓存: %s", out)
		}
		if strings.Contains(out, "uninstall") {
			t.Fatal("原生 Agent 不允许远程卸载")
		}
	}
	stopped, err := os.ReadFile(systemctlLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stopped), "stop easyhostagent-self-update.timer") ||
		!strings.Contains(string(stopped), "stop easyhostagent-self-update.service") ||
		!strings.Contains(string(stopped), "reset-failed") {
		t.Fatalf("强制更新未取消旧 systemd 更新任务：%s", stopped)
	}
}

func TestNativeUpdateFnOSOwnerScope(t *testing.T) {
	const root = "/vol3/1000/software"
	for _, tc := range []struct {
		name, path, softwareRoot, platform string
		uid                                uint32
		allowed                            bool
	}{
		{"software", root, root, "fnos", 1000, true},
		{"admin-home", "/vol3/1000", root, "fnos", 1000, true},
		{"script", root + "/easyhostagent/deploy/install.sh", root, "fnos", 1000, true},
		{"volume-parent", "/vol3", root, "fnos", 1000, false},
		{"etc-marker", "/etc/easyhostagent/managed-by-installer", root, "fnos", 1000, false},
		{"users-group-path", "/vol3/1001/software", root, "fnos", 1000, false},
		{"sibling", root + "-other", root, "fnos", 1000, false},
		{"other-platform", root, root, "linux", 1000, false},
		{"other-user-owner", root, root, "fnos", 1001, false},
		{"other-uid-root", "/vol3/1001/software", "/vol3/1001/software", "fnos", 1000, false},
		{"other-root", "/tmp/1000/software", "/tmp/1000/software", "fnos", 1000, false},
		{"wrong-root", root, root + "/deeper", "fnos", 1000, false},
		{"volume-4", "/vol4/1000/software/deploy", "/vol4/1000/software", "fnos", 1000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := fnosNativeUpdateOwner(tc.path, tc.softwareRoot, tc.platform, tc.uid)
			if got != tc.allowed {
				t.Fatalf("fnosNativeUpdateOwner(%q, %q, %q, %d)=%t want=%t",
					tc.path, tc.softwareRoot, tc.platform, tc.uid, got, tc.allowed)
			}
		})
	}
}

func TestNativeUpdateRejectsGroupWritableDirectory(t *testing.T) {
	root, runner, _, marker := nativeUpdateFixture(t)
	if err := os.Chmod(root, 0777); err != nil {
		t.Fatal(err)
	}
	err := queueNativeUpdate(context.Background(), root, "linux", "update", runner, marker, uint32(os.Geteuid()))
	if !errors.Is(err, ErrNativeUpdateUnavailable) || !strings.Contains(err.Error(), root) {
		t.Fatalf("group/world writable source must be rejected with path detail: %v", err)
	}
}

func TestMacNativeUpdateUsesStableDetachedLaunchdJob(t *testing.T) {
	root, _, result, _ := nativeUpdateFixture(t)
	for _, dir := range []string{
		filepath.Join(root, "deploy", "macos"),
		filepath.Join(root, "deploy", "state"),
		filepath.Join(root, "easyhostagent", "native", "bin"),
	} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{
		"deploy/macos/agent-install.sh",
		"deploy/lib/versions.sh",
		"deploy/lib/versions.env",
		"easyhostagent/native/.managed-by-macos-deploy",
		"easyhostagent/native/bin/easyhostagent",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	active := filepath.Join(t.TempDir(), "active")
	runner := filepath.Join(t.TempDir(), "launchctl")
	body := "#!/bin/sh\n" +
		"if [ \"$1\" = print ]; then if [ -f '" + active + "' ]; then echo 'state = running'; exit 0; else exit 113; fi; fi\n" +
		"if [ \"$1\" = remove ]; then rm -f '" + active + "'; exit 0; fi\n" +
		"if [ \"$1\" = submit ]; then touch '" + active + "'; printf '%s\\n' \"$@\" > '" + result + "'; exit 0; fi\n" +
		"exit 2\n"
	if err := os.WriteFile(runner, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	if err := queueMacNativeUpdate(context.Background(), root, "update", runner, uint32(os.Geteuid())); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		"submit", "-l", "org.cibeder.easyhostagent-self-update",
		"lockf", "-t", "300", "EASYHOSTAGENT_UPDATE_LOCK_HELD=1",
		"agent-install.sh", "easyhostagent.macos-update.lock", "update",
	} {
		if !strings.Contains(string(data), expected) {
			t.Fatalf("macOS 固定更新任务缺少 %q: %s", expected, data)
		}
	}
	// 强制更新替换旧 launchd 任务；随后普通更新合并当前新任务。
	if err := queueMacNativeUpdate(context.Background(), root, "force-update", runner, uint32(os.Geteuid())); err != nil {
		t.Fatal(err)
	}
	again, err := os.ReadFile(result)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(again), "force-update") || string(again) == string(data) {
		t.Fatalf("强制更新必须替换旧 launchd 任务：before=%s after=%s", data, again)
	}
	if err := queueMacNativeUpdate(context.Background(), root, "update", runner, uint32(os.Geteuid())); err != nil {
		t.Fatal(err)
	}
	merged, err := os.ReadFile(result)
	if err != nil || string(merged) != string(again) {
		t.Fatalf("普通更新应合并已排队的强制更新：%s %v", merged, err)
	}
	if err := queueMacNativeUpdate(context.Background(), root, "uninstall", runner, uint32(os.Geteuid())); !errors.Is(err, ErrNativeUpdateUnavailable) {
		t.Fatalf("unexpected uninstall acceptance: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "easyhostagent", "native", ".managed-by-macos-deploy")); err != nil {
		t.Fatal(err)
	}
	if err := queueMacNativeUpdate(context.Background(), root, "update", runner, uint32(os.Geteuid())); !errors.Is(err, ErrNativeUpdateUnavailable) {
		t.Fatalf("unmanaged agent accepted: %v", err)
	}
}

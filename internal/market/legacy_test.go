package market

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CiBeDerORG/EasyHostAgent/internal/bundles"
	"github.com/CiBeDerORG/EasyHostAgent/internal/config"
	"github.com/CiBeDerORG/EasyHostAgent/internal/dockerengine"
)

func legacyBundle(t *testing.T, store *bundles.Store, app string, versions ...int) string {
	t.Helper()
	manifest := fmt.Sprintf(`id: %s
runtime: {kind: docker_compose, compose_project: %s, compose_file: deploy/docker-compose.yaml}
compatibility: {platforms: [linux, fnos], architectures: [amd64, arm64]}
actions:
  install: {strategy: script, path: deploy/install.sh}
  update: {strategy: script, path: deploy/update.sh}
  uninstall: {strategy: script, path: deploy/uninstall.sh}
data: {default_retain: true}
verification: {required_services: [api]}
`, app, app)
	if app == "easynettopo" {
		manifest = strings.Replace(manifest, "platforms: [linux, fnos]", "platforms: [linux, fnos, macos]", 1)
		manifest = strings.Replace(manifest, "required_services: [api]", "required_services: [easynettopo]", 1)
	}
	v2 := len(versions) > 0 && versions[0] == 2
	if v2 {
		manifest += "schema_version: 2\nconfiguration: {config: config.yaml, secrets: secrets.yaml}\n"
	}
	sha := func(v []byte) string { return fmt.Sprintf("%x", sha256.Sum256(v)) }
	info := bundles.CandidateInfo{
		FormatVersion: 1, SourceID: testSource, ApplicationID: app,
		GitRevision: strings.Repeat("a", 40), ManifestSHA256: sha([]byte(manifest)),
	}
	var buf bytes.Buffer
	zipper := zip.NewWriter(&buf)
	write := func(name, body, mode string) {
		h := &zip.FileHeader{Name: name}
		if mode == "0755" {
			h.SetMode(0755)
		} else {
			h.SetMode(0644)
		}
		w, err := zipper.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
		if name != app+"/app.yaml" {
			info.Files = append(info.Files, bundles.CandidateFile{
				Source: name, Destination: name, Mode: mode, SizeBytes: int64(len(body)), SHA256: sha([]byte(body)),
			})
		}
	}
	write(app+"/app.yaml", manifest, "0644")
	write(app+"/deploy/docker-compose.yaml", "services: {api: {image: example}}\n", "0644")
	if v2 {
		write(app+"/config.yaml", "fields:\n- {key: APP_PORT, label: 端口, description: 测试端口, type: port, required: true, custom_input: false, default: 8123}\n", "0644")
		write(app+"/secrets.yaml", "fields:\n- {key: APP_SECRET, label: 密钥, description: 测试密钥, type: secret, required: false, custom_input: true, default: ''}\n", "0644")
		write(app+"/deploy/config.env.example", "APP_PORT=\"8123\"\n", "0644")
		write(app+"/deploy/config.secrets.example", "APP_SECRET=\"\"\n", "0644")
	}
	for _, action := range []string{"install", "update", "uninstall"} {
		body := "echo ok\n"
		if v2 {
			// 模拟生命周期脚本，实际检查 Agent 是否在执行前准备好应用配置。
			body = "test -f ../config/.env && test -f ../config/.secrets\n"
		}
		write(app+"/deploy/"+action+".sh", body, "0755")
	}
	// 用于验证新增应用的辅助文件由清单驱动修复，不依赖应用 ID 白名单。
	write(app+"/deploy/custom-migrate.sh", "echo migrate\n", "0755")
	raw, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	write("bundle-manifest.json", string(raw), "0644")
	if err := zipper.Close(); err != nil {
		t.Fatal(err)
	}
	digest := sha(buf.Bytes())
	if _, _, err := store.Put(context.Background(), digest, bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatal(err)
	}
	return digest
}

func TestLegacyDeployAdoptionRequiresGrantAndExactComposeIdentity(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	root := filepath.Join(base, "software")
	work := filepath.Join(root, "sub2api", "deploy")
	if err := os.MkdirAll(work, 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"docker-compose.yaml", "install.sh", "update.sh", "uninstall.sh"} {
		if err := os.WriteFile(filepath.Join(work, name), []byte("echo ok\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	data := filepath.Join(base, "agent-data")
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	cache, err := bundles.New(data)
	if err != nil {
		t.Fatal(err)
	}
	ref := Ref{Source: testSource, App: "sub2api"}
	digest := legacyBundle(t, cache, ref.App)
	project := dockerengine.Resource{
		ComposeProject: ref.App, Status: "running",
		Containers: []dockerengine.Container{{Labels: map[string]string{
			"com.docker.compose.project":              ref.App,
			"com.docker.compose.service":              "api",
			"com.docker.compose.project.working_dir":  work,
			"com.docker.compose.project.config_files": filepath.Join(work, "docker-compose.yaml"),
		}}},
	}
	scan := func(context.Context) (dockerengine.GroupedInventory, error) {
		return dockerengine.GroupedInventory{Complete: true, Resources: []dockerengine.Resource{project}}, nil
	}
	cfg := config.Config{SoftwareRoot: root, DataDir: data, Platform: "linux"}
	grant := testController + "/" + testSource + "/sub2api"
	agent, err := New(ctx, cfg, grant, cache, scan)
	if err != nil {
		t.Fatal(err)
	}
	if !agent.hasGrant(testController, Ref{Source: testSource, App: "portainer"}) {
		t.Fatal("已配对控制端无需逐应用授权")
	}
	rows, err := agent.Status(ctx, testController, []Ref{ref}, false)
	if err != nil || len(rows) != 1 || !rows[0].Adoptable || !rows[0].External ||
		rows[0].BlockedReason != "adoption_required" {
		t.Fatalf("真实原 Deploy 容器应可明确选择接管: %+v %v", rows, err)
	}
	if _, err := agent.Adopt(ctx, "unknown", Request{Ref: ref, Digest: digest}, func() bool { return true }); !errors.Is(err, ErrDenied) {
		t.Fatal("不得绕过 App 授权接管外部应用")
	}
	if _, err := agent.Adopt(ctx, testController, Request{Ref: ref, Digest: digest}, func() bool { return false }); !errors.Is(err, ErrDenied) {
		t.Fatal("不得绕过 Agent 配对授权")
	}
	project.Containers[0].Labels["com.docker.compose.project.working_dir"] = filepath.Join(root, "unrelated", "deploy")
	if _, err := agent.Adopt(ctx, testController, Request{Ref: ref, Digest: digest}, func() bool { return true }); !errors.Is(err, ErrConflict) {
		t.Fatalf("外部工作目录不匹配时必须禁止接管: %v", err)
	}
	project.Containers[0].Labels["com.docker.compose.project.working_dir"] = work
	before, err := os.ReadFile(filepath.Join(work, "docker-compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := agent.Adopt(ctx, testController, Request{Ref: ref, Digest: digest}, func() bool { return true })
	if err != nil || !accepted.Managed || accepted.Mode != legacyDeployMode || accepted.Action != "adopt" {
		t.Fatalf("原部署接管失败: %+v %v", accepted, err)
	}
	after, err := os.ReadFile(filepath.Join(work, "docker-compose.yaml"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("接管不应改动原有 Compose 文件")
	}
	rows, err = agent.Status(ctx, testController, []Ref{ref}, false)
	if err != nil || len(rows) != 1 || !rows[0].Managed || rows[0].External || rows[0].Mode != legacyDeployMode {
		t.Fatalf("接管后应正常允许受管应用操作: %+v %v", rows, err)
	}
	// Existing scripts are exercised in the legacy directory, without
	// materializing a second copy under .easyhostagent-apps.
	if err := os.WriteFile(filepath.Join(work, "update.sh"), []byte("printf updated > ../updated\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.Start(ctx, testController, "update", Request{Ref: ref, Digest: digest}, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	agent.jobs.Wait()
	if out, err := os.ReadFile(filepath.Join(root, "sub2api", "updated")); err != nil || string(out) != "updated" {
		t.Fatalf("更新未调用原 Deploy 目录脚本: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".easyhostagent-apps")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("接管的旧应用不应新建独立安装工作区")
	}
	// Simulate stopped Docker containers being replaced by the original
	// Deploy update script; the binding remains but mismatched labels block.
	project.Containers[0].Labels["com.docker.compose.project.config_files"] = "/tmp/untrusted-compose.yaml"
	rows, err = agent.Status(ctx, testController, []Ref{ref}, false)
	if err != nil || !rows[0].External || rows[0].Allowed || rows[0].BlockedReason != "legacy_identity_mismatch" {
		t.Fatalf("路径漂移后操作必须锁定: %+v %v", rows, err)
	}
}

func TestForceUpdateRepairsMissingLegacyScriptAndPreservesData(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	root := filepath.Join(base, "software")
	work := filepath.Join(root, "sub2api", "deploy")
	if err := os.MkdirAll(work, 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"docker-compose.yaml", "install.sh", "update.sh"} {
		if err := os.WriteFile(filepath.Join(work, name), []byte("echo ok\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	// Existing update script is the actual original Deploy entrypoint.
	if err := os.WriteFile(filepath.Join(work, "update.sh"), []byte("printf updated > ../updated\n"), 0755); err != nil {
		t.Fatal(err)
	}
	// Simulate a legacy Deploy installation whose Compose file was removed.
	// Docker labels still identify the original Compose project and path.
	if err := os.Remove(filepath.Join(work, "docker-compose.yaml")); err != nil {
		t.Fatal(err)
	}
	dataFile := filepath.Join(root, "sub2api", "data", "postgres", "sentinel")
	if err := os.MkdirAll(filepath.Dir(dataFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dataFile, []byte("do-not-change"), 0600); err != nil {
		t.Fatal(err)
	}
	secrets := filepath.Join(root, "deploy", ".secrets")
	if err := os.MkdirAll(filepath.Dir(secrets), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secrets, []byte("SENSITIVE=unchanged\n"), 0600); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(base, "agent-data")
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	cache, err := bundles.New(data)
	if err != nil {
		t.Fatal(err)
	}
	ref := Ref{Source: testSource, App: "sub2api"}
	digest := legacyBundle(t, cache, ref.App)
	project := dockerengine.Resource{ComposeProject: ref.App, Status: "running", Containers: []dockerengine.Container{{Labels: map[string]string{
		"com.docker.compose.project":              ref.App,
		"com.docker.compose.service":              "api",
		"com.docker.compose.project.working_dir":  work,
		"com.docker.compose.project.config_files": filepath.Join(work, "docker-compose.yaml"),
	}}}}
	cfg := config.Config{SoftwareRoot: root, DataDir: data, Platform: "linux"}
	agent, err := New(ctx, cfg, testController+"/"+testSource+"/sub2api", cache,
		func(context.Context) (dockerengine.GroupedInventory, error) {
			return dockerengine.GroupedInventory{Complete: true, Resources: []dockerengine.Resource{project}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := agent.Status(ctx, testController, []Ref{ref}, false)
	if err != nil || len(rows) != 1 || !rows[0].ForceUpdatable || rows[0].BlockedReason != "legacy_scripts_missing" {
		t.Fatalf("旧 Deploy 缺卸载脚本时应可申请强制更新: %+v %v", rows, err)
	}
	request := Request{Ref: ref, Digest: digest, ConfirmExternal: true}
	for _, bad := range []struct {
		controller string
		confirm    bool
		authorized bool
	}{
		{testController, false, true},
		{"wrong-controller", true, true},
		{testController, true, false},
	} {
		request.ConfirmExternal = bad.confirm
		_, err := agent.ForceUpdate(ctx, bad.controller, request, func() bool { return bad.authorized })
		if err == nil {
			t.Fatal("强制更新不得绕过用户确认或本机授权")
		}
	}
	request.ConfirmExternal = true
	project.Containers[0].Labels["com.docker.compose.project.config_files"] = "/tmp/unrelated.yaml"
	if _, err := agent.ForceUpdate(ctx, testController, request, func() bool { return true }); !errors.Is(err, ErrConflict) {
		t.Fatalf("不能接管同名其他项目: %v", err)
	}
	project.Containers[0].Labels["com.docker.compose.project.config_files"] = filepath.Join(work, "docker-compose.yaml")
	accepted, err := agent.ForceUpdate(ctx, testController, request, func() bool { return true })
	if err != nil || !accepted.Managed || accepted.Mode != legacyDeployMode || accepted.Action != "update" || accepted.Result != "running" {
		t.Fatalf("强制更新未正确受理: %+v %v", accepted, err)
	}
	agent.jobs.Wait()
	rec, err := agent.read(ref.App)
	if err != nil || rec.Result != "succeeded" || rec.Action != "update" {
		t.Fatalf("强制更新没有成功完成: %+v %v", rec, err)
	}
	if content, err := os.ReadFile(filepath.Join(root, "sub2api", "updated")); err != nil || string(content) != "updated" {
		t.Fatal("没有实际执行既有 Deploy update.sh")
	}
	if st, err := os.Stat(filepath.Join(work, "uninstall.sh")); err != nil || st.Mode().Perm() != 0755 {
		t.Fatal("没有从可信包修复缺失的卸载脚本")
	}
	if st, err := os.Stat(filepath.Join(work, "custom-migrate.sh")); err != nil || st.Mode().Perm() != 0755 {
		t.Fatal("没有按清单修复新增的应用辅助脚本")
	}
	compose, err := os.ReadFile(filepath.Join(work, "docker-compose.yaml"))
	if err != nil || string(compose) != "services: {api: {image: example}}\n" {
		t.Fatalf("没有从固定 Git 应用包恢复缺失的 Compose 文件: %q %v", compose, err)
	}
	for path, expected := range map[string]string{dataFile: "do-not-change", secrets: "SENSITIVE=unchanged\n"} {
		actual, err := os.ReadFile(path)
		if err != nil || string(actual) != expected {
			t.Fatalf("强制更新修改了原始数据或凭据: %s %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".easyhostagent-apps")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("不应创建第二套应用工作目录")
	}
	// 已受管项目的强制更新走普通 update 校验，不会再次接管或建立第二套目录。
	repeated, err := agent.ForceUpdate(ctx, testController, request, func() bool { return true })
	if err != nil || repeated.Action != "update" || !repeated.Managed {
		t.Fatalf("已受管应用应可执行受控强制更新: %+v %v", repeated, err)
	}
	agent.jobs.Wait()
	if _, err := os.Stat(filepath.Join(root, ".easyhostagent-apps")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("重复强制更新不应创建第二套应用目录")
	}
}

func TestForceUpdateRepairsUnsafeComposeAndBacksItUp(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	root := filepath.Join(base, "software")
	work := filepath.Join(root, "sub2api", "deploy")
	if err := os.MkdirAll(work, 0755); err != nil {
		t.Fatal(err)
	}
	composePath := filepath.Join(work, "docker-compose.yaml")
	if err := os.WriteFile(composePath, []byte("services: {}\n"), 0666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(composePath, 0666); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(base, "agent-data")
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	cache, err := bundles.New(data)
	if err != nil {
		t.Fatal(err)
	}
	digest := legacyBundle(t, cache, "sub2api")
	info, files, err := cache.ReadCandidate(digest)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{SoftwareRoot: root, DataDir: data, Platform: "linux"}
	agent, err := New(ctx, cfg, testController+"/"+testSource+"/sub2api", cache, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := agent.restoreLegacyScripts("sub2api", info, files); err != nil {
		t.Fatal(err)
	}
	actual, err := os.ReadFile(composePath)
	if err != nil || string(actual) != "services: {api: {image: example}}\n" {
		t.Fatalf("不安全 Compose 文件没有被可信版本替换: %q %v", actual, err)
	}
	st, err := os.Stat(composePath)
	if err != nil || st.Mode().Perm() != 0644 {
		t.Fatalf("恢复后的 Compose 文件权限不正确: %v %v", st, err)
	}
	backups, err := filepath.Glob(filepath.Join(data, "app-records", "sub2api-force-update-docker-compose.yaml-*.bak"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("原 Compose 文件没有备份: %v %v", backups, err)
	}
}

func TestLegacyGrantConfigDoesNotRestrictPairedController(t *testing.T) {
	base := t.TempDir()
	cfg := config.Config{DataDir: filepath.Join(base, "data"), SoftwareRoot: filepath.Join(base, "software"), Platform: "linux"}
	if err := os.MkdirAll(cfg.DataDir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, oldValue := range []string{"", "nonsense", testController + "/" + testSource + "/sub2api"} {
		s, err := New(context.Background(), cfg, oldValue, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, app := range []string{"sub2api", "portainer", "brand-new-app"} {
			if !s.hasGrant(testController, Ref{Source: testSource, App: app}) {
				t.Fatalf("有效控制端不应按应用授权: %s", app)
			}
		}
		if s.hasGrant("unknown", Ref{Source: testSource, App: "sub2api"}) {
			t.Fatal("无效控制端标识不能获得应用权限")
		}
	}
}

func TestHistoricalOpenCodeComposeProjectIsOnlyReadOnlyLinked(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	root := filepath.Join(base, "software")
	data := filepath.Join(base, "data")
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	cache, err := bundles.New(data)
	if err != nil {
		t.Fatal(err)
	}
	ref := Ref{Source: testSource, App: "opencode"}
	work := filepath.Join(root, "opencode", "deploy")
	project := dockerengine.Resource{
		ComposeProject: "deploy",
		Status:         "running",
		Containers: []dockerengine.Container{{Labels: map[string]string{
			"com.docker.compose.project":              "deploy",
			"com.docker.compose.service":              "opencode",
			"com.docker.compose.project.working_dir":  work,
			"com.docker.compose.project.config_files": filepath.Join(work, "docker-compose.yaml"),
		}}},
	}
	svc, err := New(ctx, config.Config{SoftwareRoot: root, DataDir: data, Platform: "linux"},
		testController+"/"+testSource+"/opencode", cache,
		func(context.Context) (dockerengine.GroupedInventory, error) {
			return dockerengine.GroupedInventory{Complete: true, Resources: []dockerengine.Resource{project}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := svc.Status(ctx, testController, []Ref{ref}, false)
	if err != nil || len(rows) != 1 || rows[0].State != "running" ||
		!rows[0].External || rows[0].Allowed || rows[0].Adoptable || rows[0].ForceUpdatable ||
		rows[0].BlockedReason != "legacy_project_name" {
		t.Fatalf("历史 OpenCode 应仅显示受保护的已运行状态: %+v %v", rows, err)
	}
	project.Containers[0].Labels["com.docker.compose.project.working_dir"] = filepath.Join(root, "unrelated", "deploy")
	rows, err = svc.Status(ctx, testController, []Ref{ref}, false)
	if err != nil || rows[0].State != "not_installed" || rows[0].External {
		t.Fatalf("目录不一致不能关联同名容器: %+v %v", rows, err)
	}
}

func TestNewDeployAppUsesCanonicalDirectoryWithoutAppGrant(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	softwareRoot := filepath.Join(base, "software")
	data := filepath.Join(base, "data")
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	cache, err := bundles.New(data)
	if err != nil {
		t.Fatal(err)
	}
	ref := Ref{Source: testSource, App: "brand-new-app"}
	digest := legacyBundle(t, cache, ref.App)
	agent, err := New(ctx, config.Config{SoftwareRoot: softwareRoot, DataDir: data, Platform: "linux"}, "", cache,
		func(context.Context) (dockerengine.GroupedInventory, error) {
			return dockerengine.GroupedInventory{Complete: true}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := agent.Start(ctx, testController, "install", Request{Ref: ref, Digest: digest}, func() bool { return true })
	if err != nil || !rec.Managed || rec.Mode != directDeployMode {
		t.Fatalf("新 Deploy 应用未通过通用安装流程: %+v %v", rec, err)
	}
	agent.jobs.Wait()
	installed, err := agent.read(ref.App)
	if err != nil || installed.Result != "succeeded" {
		t.Fatalf("安装脚本执行异常: %+v %v", installed, err)
	}
	for _, path := range []string{
		filepath.Join(softwareRoot, ref.App, "deploy", "install.sh"),
		filepath.Join(softwareRoot, ref.App, "deploy", "custom-migrate.sh"),
		filepath.Join(softwareRoot, "deploy", ".env"),
		filepath.Join(softwareRoot, "deploy", ".secrets"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("标准 Deploy 文件缺失: %s: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(softwareRoot, ".easyhostagent-apps")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("标准 Deploy 应用不应再新建私有安装目录")
	}
	// 受管记录仍存在时，断线或容器消失只报告 missing，不把数据或脚本当作已卸载。
	rows, err := agent.Status(ctx, testController, []Ref{ref}, false)
	if err != nil || len(rows) != 1 || rows[0].State != "missing" || !rows[0].Managed {
		t.Fatalf("缺失的容器不得触发误卸载: %+v %v", rows, err)
	}
}

func TestUnlistedLegacyDeployAppCanBeLinkedWithoutPerAppGrant(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	root := filepath.Join(base, "software")
	data := filepath.Join(base, "data")
	work := filepath.Join(root, "brand-new-app", "deploy")
	if err := os.MkdirAll(work, 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"docker-compose.yaml", "install.sh", "update.sh", "uninstall.sh"} {
		if err := os.WriteFile(filepath.Join(work, name), []byte("echo ok\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	cache, err := bundles.New(data)
	if err != nil {
		t.Fatal(err)
	}
	ref := Ref{Source: testSource, App: "brand-new-app"}
	digest := legacyBundle(t, cache, ref.App)
	project := dockerengine.Resource{ComposeProject: ref.App, Status: "running",
		Containers: []dockerengine.Container{{Labels: map[string]string{
			"com.docker.compose.project":              ref.App,
			"com.docker.compose.service":              "api",
			"com.docker.compose.project.working_dir":  work,
			"com.docker.compose.project.config_files": filepath.Join(work, "docker-compose.yaml"),
		}}},
	}
	agent, err := New(ctx, config.Config{SoftwareRoot: root, DataDir: data, Platform: "linux"}, "", cache,
		func(context.Context) (dockerengine.GroupedInventory, error) {
			return dockerengine.GroupedInventory{Complete: true, Resources: []dockerengine.Resource{project}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := agent.Status(ctx, testController, []Ref{ref}, false)
	if err != nil || len(rows) != 1 || !rows[0].Adoptable || !rows[0].External {
		t.Fatalf("未登记的新应用应识别可信 Deploy 安装: %+v %v", rows, err)
	}
	rec, err := agent.Adopt(ctx, testController, Request{Ref: ref, Digest: digest}, func() bool { return true })
	if err != nil || !rec.Managed || rec.Mode != legacyDeployMode {
		t.Fatalf("新应用无法自动关联: %+v %v", rec, err)
	}
}

func TestFailedDirectInstallCanRetryNewBundle(t *testing.T) {
	for _, tc := range []struct {
		name      string
		result    string
		project   string
		complete  bool
		same      bool
		wantError bool
	}{
		{name: "failed-no-container", result: "failed", complete: true},
		{name: "failed-owned-container", result: "failed", project: "owned", complete: true},
		{name: "failed-same-bundle", result: "failed", project: "owned", complete: true, same: true},
		{name: "failed-external-container", result: "failed", project: "external", complete: true, wantError: true},
		{name: "failed-incomplete-scan", result: "failed", complete: false, wantError: true},
		{name: "succeeded-new-bundle", result: "succeeded", complete: true, wantError: true},
		{name: "unknown-new-bundle", result: "unknown", complete: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			base := t.TempDir()
			root := filepath.Join(base, "software")
			data := filepath.Join(base, "data")
			if err := os.MkdirAll(data, 0700); err != nil {
				t.Fatal(err)
			}
			cache, err := bundles.New(data)
			if err != nil {
				t.Fatal(err)
			}
			ref := Ref{Source: testSource, App: "retry-demo"}
			oldDigest := legacyBundle(t, cache, ref.App, 2)
			digest := legacyBundle(t, cache, ref.App)
			if tc.same {
				digest = oldDigest
			}
			work := filepath.Join(root, ref.App, "deploy")
			snap := dockerengine.GroupedInventory{Complete: tc.complete}
			if tc.project != "" {
				projectWork := work
				if tc.project == "external" {
					projectWork = filepath.Join(root, "foreign", "deploy")
				}
				snap.Resources = []dockerengine.Resource{{
					ComposeProject: ref.App, Status: "stopped",
					Containers: []dockerengine.Container{{Labels: map[string]string{
						"com.docker.compose.project":              ref.App,
						"com.docker.compose.service":              "api",
						"com.docker.compose.project.working_dir":  projectWork,
						"com.docker.compose.project.config_files": filepath.Join(projectWork, "docker-compose.yaml"),
					}}},
				}}
			}
			agent, err := New(ctx, config.Config{SoftwareRoot: root, DataDir: data, Platform: "linux"}, "", cache,
				func(context.Context) (dockerengine.GroupedInventory, error) { return snap, nil })
			if err != nil {
				t.Fatal(err)
			}
			// 模拟脚本失败后的持久记录与用户数据，不通过删除记录来解除冲突。
			if err := agent.save(Record{Ref: ref, Digest: oldDigest, Managed: true, Mode: directDeployMode, Action: "install", Result: tc.result}); err != nil {
				t.Fatal(err)
			}
			keep := filepath.Join(root, ref.App, "data", "keep")
			if err := os.MkdirAll(filepath.Dir(keep), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keep, []byte("preserve"), 0600); err != nil {
				t.Fatal(err)
			}
			rec, err := agent.Start(ctx, testController, "install", Request{Ref: ref, Digest: digest}, func() bool { return true })
			if tc.wantError {
				if err == nil {
					agent.jobs.Wait()
					t.Fatal("不安全的安装重试被允许")
				}
			} else {
				if err != nil || rec.Digest != digest || rec.Result != "running" {
					t.Fatalf("失败安装不能重新执行：%+v %v", rec, err)
				}
				agent.jobs.Wait()
				rec, err = agent.read(ref.App)
				if err != nil || rec.Result != "succeeded" || rec.Digest != digest || !rec.Managed {
					t.Fatalf("重试结果异常：%+v %v", rec, err)
				}
			}
			if contents, err := os.ReadFile(keep); err != nil || string(contents) != "preserve" {
				t.Fatalf("重试不得删除用户数据：%v", err)
			}
		})
	}
}

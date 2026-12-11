package market

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CiBeDerORG/EasyHostAgent/internal/bundles"
	"github.com/CiBeDerORG/EasyHostAgent/internal/dockerengine"
)

func TestEditPortConfigPreservesOtherFieldsAndRejectsConflicts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	original := "# preserve\nEXTRA_PORTS=\"18000-18002\"\nWEB_PORT=\"3080\"\nWORK_DIR=\"/workspace\"\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	env, err := readConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	state := portConfigState{
		record: Record{Ref: Ref{App: "demo"}},
		env:    env,
		values: map[string]string{"EXTRA_PORTS": "18000-18002", "WEB_PORT": "3080", "WORK_DIR": "/workspace"},
	}
	state.manifest.ID = "demo"
	state.portDefinition = []byte("PORT_MAPPING_CONFIG_KEY=EXTRA_PORTS\nPORT_MAPPING_BIND_ADDRESS_KEY=BIND_IP\n")
	state.values["BIND_IP"] = "127.0.0.1"
	state.manifest.Config = []field{
		{Key: "BIND_IP", Type: "ipv4", Target: "env"},
		{Key: "EXTRA_PORTS", Type: "port_ranges", Target: "env"},
		{Key: "WEB_PORT", Type: "port", Target: "env"},
		{Key: "WORK_DIR", Type: "string", Target: "env"},
	}
	state.manifest.Ports = append(state.manifest.Ports, struct {
		Protocol      string
		HostPortKey   string `yaml:"host_port_key"`
		ContainerPort int    `yaml:"container_port"`
	}{Protocol: "tcp", HostPortKey: "WEB_PORT", ContainerPort: 3080})
	state.snapshot.Resources = []dockerengine.Resource{
		{ComposeProject: "demo", Containers: []dockerengine.Container{
			{State: "running", Ports: []dockerengine.Port{
				{IP: "127.0.0.1", PublicPort: 18010, Type: "tcp"},
				{IP: "127.0.0.1", PublicPort: 18011, Type: "tcp"},
				{IP: "127.0.0.1", PublicPort: 18012, Type: "tcp"},
			}},
		}},
		{ComposeProject: "other", Containers: []dockerengine.Container{
			{State: "running", Ports: []dockerengine.Port{{PublicPort: 18005, Type: "tcp"}}},
		}},
	}
	for _, input := range []map[string]string{
		{}, {"WORK_DIR": "/other"}, {"EXTRA_PORTS": "3080"},
		{"EXTRA_PORTS": "18005"}, {"EXTRA_PORTS": "18000-18100"},
		{"EXTRA_PORTS": "18000", "WEB_PORT": "9999"},
	} {
		if _, err := updatePortConfig(state, input); err == nil {
			t.Fatalf("接受了非法配置 %v", input)
		}
	}
	for _, value := range []string{"18010-18012", ""} {
		got, err := updatePortConfig(state, map[string]string{"EXTRA_PORTS": value})
		want := strings.Replace(original, "18000-18002", value, 1)
		if err != nil || string(got) != want {
			t.Fatalf("配置修改不正确：%q %v", got, err)
		}
	}
}

func TestConfigurePortsRollbackRestoresConfigAndRecord(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "rollback"}[fails], func(t *testing.T) {
			root := t.TempDir()
			work := filepath.Join(root, "demo", "deploy")
			conf := filepath.Join(root, "demo", "config")
			records := filepath.Join(root, "records")
			for _, dir := range []string{work, conf, records} {
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(conf, ".env")
			old, next := []byte("EXTRA_PORTS=\"18000\"\n"), []byte("EXTRA_PORTS=\"18001\"\n")
			if err := os.WriteFile(path, old, 0600); err != nil {
				t.Fatal(err)
			}
			script := "#!/bin/bash\nexit 0\n"
			if fails {
				script = "#!/bin/bash\ngrep -q 18000 ../config/.env\n"
			}
			if err := os.WriteFile(filepath.Join(work, "reconfigure-ports.sh"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			s := &Service{ctx: context.Background(), root: filepath.Join(root, ".easyhostagent-apps"), records: records, platform: "linux", active: "demo"}
			rec := Record{Ref: Ref{App: "demo", Source: testSource}, Managed: true, Mode: directDeployMode,
				Action: "configure_ports", Result: "running"}
			s.jobs.Add(1)
			s.runPortConfig(rec, portConfigState{path: path, raw: old}, next, func() bool { return true })
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := s.read("demo")
			if err != nil || s.active != "" || !saved.Managed {
				t.Fatalf("操作状态异常: %+v %v", saved, err)
			}
			if fails {
				if string(got) != string(old) || saved.Result != "failed" || !strings.Contains(saved.Message, "已恢复旧配置和容器") {
					t.Fatalf("失败后未恢复：%q %+v", got, saved)
				}
			} else if string(got) != string(next) || saved.Result != "succeeded" {
				t.Fatalf("保存失败：%q %+v", got, saved)
			}
		})
	}
}

func TestPortConfigRequiresOptInFieldAndFixedEntry(t *testing.T) {
	path := "demo/deploy/reconfigure-ports.sh"
	info := bundles.CandidateInfo{ApplicationID: "demo", Files: []bundles.CandidateFile{
		{Source: path, Destination: path, Mode: "0755"},
	}}
	files := map[string][]byte{path: []byte("#!/bin/bash\n")}
	m := manifest{Version: 2}
	if portConfigDeclared(m, info, files) {
		t.Fatal("预置脚本不能自动开启未声明的端口配置能力")
	}
	m.Config = []field{{Key: "EXTRA_PORTS", Type: "port_ranges", Target: "env"}}
	if !portConfigDeclared(m, info, files) {
		t.Fatal("声明字段与固定入口同时存在时应该启用")
	}
	no := false
	m.Config[0].Editable = &no
	if portConfigDeclared(m, info, files) {
		t.Fatal("只读字段不能启用编辑能力")
	}
	m.Config[0].Editable = nil
	info.Files[0].Mode = "0644"
	if portConfigDeclared(m, info, files) {
		t.Fatal("非可执行入口不能启用编辑能力")
	}
}

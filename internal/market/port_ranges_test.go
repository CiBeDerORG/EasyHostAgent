package market

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPortRangeFieldValidation(t *testing.T) {
	f := field{Key: "EXTRA_PORTS", Type: "port_ranges", Target: "env"}
	for _, value := range []string{"", "1", "3000,18000-18049", "65436-65535"} {
		if err := f.validate(value); err != nil {
			t.Fatalf("拒绝合法范围 %q: %v", value, err)
		}
	}
	for _, value := range []string{"0", "65536", "010", "10-", "2-1", "3000-3100", "3000-3002,3001", "3000,", "3000:3000", " 3000"} {
		if err := f.validate(value); err == nil {
			t.Fatalf("接受非法范围 %q", value)
		}
	}
}

func TestPortRangesReserveApplicationPorts(t *testing.T) {
	var m manifest
	m.Config = []field{{Key: "EXTRA_PORTS", Type: "port_ranges", Target: "env"}}
	if err := m.validatePortRangeValues(map[string]string{"EXTRA_PORTS": "3000-3005"}); err != nil {
		t.Fatal(err)
	}
	// 同一应用的多个范围字段也不能相互冲突。
	m.Config = append(m.Config, field{Key: "MORE_PORTS", Type: "port_ranges", Target: "env"})
	if err := m.validatePortRangeValues(map[string]string{"EXTRA_PORTS": "3000-3005", "MORE_PORTS": "3005"}); err == nil {
		t.Fatal("重复端口未被拒绝")
	}
}

func TestDeployComposeFilesWithFixedOverride(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "deploy", "docker-compose.yaml")
	override := filepath.Join(root, "config", "docker-compose.easy.yaml")
	if err := os.Mkdir(filepath.Dir(override), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(override, []byte("services: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, actual := range []string{base, base + "," + override} {
		if !validDeployComposeFiles(actual, base, override) {
			t.Fatal("拒绝合法 Compose 组合")
		}
	}
	for _, actual := range []string{override, base + ",/tmp/other.yaml", base + "," + override + ",other.yaml"} {
		if validDeployComposeFiles(actual, base, override) {
			t.Fatal("接受了非法 Compose 组合")
		}
	}
	if err := os.Remove(override); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(base, override); err != nil {
		t.Fatal(err)
	}
	if validDeployComposeFiles(base+","+override, base, override) {
		t.Fatal("接受了符号链接")
	}
}

package market

import (
	"net"
	"strconv"
	"testing"

	"github.com/CiBeDerORG/EasyHostAgent/internal/dockerengine"
)

func TestPortPreflightDetectsNativeListenerAndSkipsOwnMapping(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	m := manifest{ID: "demo", Version: 2, Config: []field{
		{Key: "EXTRA_PORTS", Type: "port_ranges", Target: "env"},
		{Key: "BIND_IP", Type: "ipv4", Target: "env"},
	}}
	definition := []byte("PORT_MAPPING_CONFIG_KEY=EXTRA_PORTS\nPORT_MAPPING_BIND_ADDRESS_KEY=BIND_IP\n")
	values := map[string]string{"EXTRA_PORTS": strconv.Itoa(port), "BIND_IP": "127.0.0.1"}
	var snap dockerengine.GroupedInventory
	if err := preflightPublishedPorts(m, definition, snap, values); err == nil {
		t.Fatal("未发现真实宿主 TCP 监听冲突")
	}
	snap.Resources = []dockerengine.Resource{
		{ComposeProject: "demo", Containers: []dockerengine.Container{
			{State: "running", Ports: []dockerengine.Port{
				{IP: "127.0.0.1", Type: "tcp", PublicPort: uint16(port)},
			}},
		}},
	}
	if err := preflightPublishedPorts(m, definition, snap, values); err != nil {
		t.Fatal("现有自有映射不应该冲突", err)
	}
	snap.Resources = nil
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if err := preflightPublishedPorts(m, definition, snap, values); err != nil {
		t.Fatal("空闲端口不应该冲突", err)
	}
	if err := preflightPublishedPorts(m, nil, snap, values); err == nil {
		t.Fatal("缺少固定绑定声明仍通过")
	}
	values["EXTRA_PORTS"] = ""
	if err := preflightPublishedPorts(m, nil, snap, values); err != nil {
		t.Fatal("未启用能力不应检查端口", err)
	}
}

package subscribe

import (
	"encoding/base64"
	"testing"
)

func TestIsInternalServer(t *testing.T) {
	internal := []string{
		"127.0.0.1", "127.8.8.8", "::1", "[::1]",
		"10.0.0.1", "10.255.255.254", "172.16.0.1", "172.31.255.1", "192.168.70.92",
		"169.254.169.254", // cloud metadata
		"100.64.0.1", "100.127.255.254",
		"198.18.0.5", "198.19.255.1",
		"0.0.0.0", "0.1.2.3", "::",
		"224.0.0.1", "239.255.255.250", "255.255.255.255", "240.0.0.1",
		"fc00::1", "fd12:3456::1", "fe80::1", "[fe80::1]", "ff02::1",
		"::ffff:10.0.0.1", "::ffff:127.0.0.1", // v4-mapped
		"localhost", "LOCALHOST", "localhost.", "foo.localhost", "a.b.localhost.",
		" 10.0.0.1 ",
	}
	for _, s := range internal {
		if !isInternalServer(s) {
			t.Errorf("%q: want internal, got public", s)
		}
	}

	public := []string{
		"", "1.1.1.1", "8.8.8.8", "47.52.1.1", "172.15.0.1", "172.32.0.1",
		"192.167.0.1", "192.169.0.1", "11.0.0.1", "100.63.255.255", "100.128.0.0",
		"198.17.255.255", "198.20.0.0", "223.255.255.255",
		"2001:4860:4860::8888", "2606:4700::1111",
		"hk01.example.com", "p20.wdiggera.xyz", "notlocalhost", "localhost.example.com",
		"localhostname.com",
	}
	for _, s := range public {
		if isInternalServer(s) {
			t.Errorf("%q: want public, got internal", s)
		}
	}
}

// One node on 10/8 and one public node, through every parser. Only the
// public one may survive ParseBytes, and the subscription as a whole must
// still parse (a dropped node is not a parse error).
func TestParseBytes_DropsInternalServers(t *testing.T) {
	ssURI := func(server string) string {
		userinfo := base64.RawURLEncoding.EncodeToString([]byte("aes-256-gcm:pw"))
		return "ss://" + userinfo + "@" + server + ":8388#n"
	}
	cases := map[string]struct {
		format string
		body   string
	}{
		"clash": {"clash", "proxies:\n" +
			"  - {name: bad, type: ss, server: 10.0.0.5, port: 8388, cipher: aes-256-gcm, password: p}\n" +
			"  - {name: good, type: ss, server: 1.1.1.1, port: 8388, cipher: aes-256-gcm, password: p}\n"},
		"singbox": {"singbox", `{"outbounds":[` +
			`{"type":"shadowsocks","tag":"bad","server":"192.168.1.1","server_port":8388,"method":"aes-256-gcm","password":"p"},` +
			`{"type":"shadowsocks","tag":"good","server":"1.1.1.1","server_port":8388,"method":"aes-256-gcm","password":"p"}]}`},
		"sip008": {"sip008", `[` +
			`{"remarks":"bad","server":"127.0.0.1","server_port":8388,"method":"aes-256-gcm","password":"p"},` +
			`{"remarks":"good","server":"1.1.1.1","server_port":8388,"method":"aes-256-gcm","password":"p"}]`},
		"uri": {"uri", ssURI("localhost") + "\n" + ssURI("1.1.1.1") + "\n"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			res, err := ParseBytes("sub", c.format, []byte(c.body))
			if err != nil {
				t.Fatalf("parse error: %v", err)
			}
			if len(res.Outbounds) != 1 {
				t.Fatalf("want 1 node kept, got %d: %#v", len(res.Outbounds), res.Outbounds)
			}
			if srv, _ := res.Outbounds[0]["server"].(string); srv != "1.1.1.1" {
				t.Errorf("kept the wrong node: server=%q", srv)
			}
		})
	}
}

// Every node internal → zero nodes, not an error. Refresh treats that as
// outcome "zero_nodes", which is what we want: the upstream answered.
func TestParseBytes_AllInternalIsZeroNodesNotError(t *testing.T) {
	body := "proxies:\n  - {name: a, type: ss, server: 10.0.0.1, port: 1, cipher: aes-256-gcm, password: p}\n"
	res, err := ParseBytes("sub", "clash", []byte(body))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(res.Outbounds) != 0 {
		t.Fatalf("want 0 nodes, got %d", len(res.Outbounds))
	}
}

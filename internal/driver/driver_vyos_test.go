package driver

import (
	"strings"
	"testing"
)

// vyosConfig is a trimmed "show configuration commands" dump in the exact
// quoting VyOS 2026.03 emits, with the secrets parameterised so a rotated
// secret can be compared against the original.
func vyosConfig(hash, apiKey, wgKey, bgpPass string) string {
	return "set interfaces ethernet eth1 vif 302 description 'CORE: bdr1 link ATHENA 2026-11-28'\n" +
		"set interfaces wireguard wg0 private-key '" + wgKey + "'\n" +
		"set interfaces wireguard wg0 peer adl1 preshared-key '" + wgKey + "'\n" +
		"set interfaces wireguard wg0 peer adl1 public-key 'PUBKEYabc='\n" +
		"set protocols bgp neighbor 192.0.2.1 password '" + bgpPass + "'\n" +
		"set protocols bgp neighbor 192.0.2.1 description 'Transit: up since 2026-11-28 02:40:00'\n" +
		"set service https api keys id vymanager key '" + apiKey + "'\n" +
		"set service snmp community public123 authorization 'ro'\n" +
		"set system login radius server 192.0.2.9 key '" + bgpPass + "'\n" +
		"set system login user vyos authentication encrypted-password '" + hash + "'\n" +
		"set system login user vyos authentication plaintext-password ''\n" +
		"set system login user vyos authentication public-keys centra key 'AAAAB3NzaC1yc2E'\n" +
		"set system login user vyos authentication public-keys centra type 'ssh-rsa'\n" +
		"set vpn ipsec authentication psk peer1 secret '" + bgpPass + "'\n"
}

func TestVyOSDriverContract(t *testing.T) {
	d, ok := Get("vyos")
	if !ok {
		t.Fatal("vyos driver not registered")
	}
	if d.Transport != "ssh-exec" {
		t.Errorf("vyos transport = %q, want ssh-exec (non-interactive vbash prints nothing for a bare op-mode command)", d.Transport)
	}
	if len(d.Config) != 1 || !strings.HasPrefix(d.Config[0], "/opt/vyatta/bin/vyatta-op-cmd-wrapper ") {
		t.Errorf("vyos config = %q, want the op-mode wrapper", d.Config)
	}
	if !d.StrictExit {
		t.Error("vyos must set StrictExit: a dropped connection must not commit a truncated export")
	}
	if !d.RawNormalize {
		t.Error("vyos must set RawNormalize: descriptions carry dates the generic masker would rewrite")
	}
}

func TestVyOSMasksSecrets(t *testing.T) {
	d, _ := Get("vyos")
	a := d.Clean(vyosConfig("$6$saltA$hashA", "apikeyA", "wgkeyA=", "bgpA"))
	b := d.Clean(vyosConfig("$6$saltB$hashB", "apikeyB", "wgkeyB=", "bgpB"))
	if a != b {
		t.Fatalf("a rotated secret must not produce a diff:\n--- a ---\n%s--- b ---\n%s", a, b)
	}
	for _, secret := range []string{"hashA", "apikeyA", "wgkeyA", "bgpA"} {
		if strings.Contains(a, secret) {
			t.Errorf("secret %q leaked into the cleaned config:\n%s", secret, a)
		}
	}
	for _, line := range []string{
		"set interfaces wireguard wg0 private-key '<SECRET>'",
		"set interfaces wireguard wg0 peer adl1 preshared-key '<SECRET>'",
		"set protocols bgp neighbor 192.0.2.1 password '<SECRET>'",
		"set service https api keys id vymanager key '<SECRET>'",
		"set system login radius server 192.0.2.9 key '<SECRET>'",
		"set system login user vyos authentication encrypted-password '<SECRET>'",
		"set system login user vyos authentication plaintext-password '<SECRET>'",
		"set vpn ipsec authentication psk peer1 secret '<SECRET>'",
		// kept verbatim: not secrets
		"set interfaces wireguard wg0 peer adl1 public-key 'PUBKEYabc='",
		"set system login user vyos authentication public-keys centra key 'AAAAB3NzaC1yc2E'",
		"set service snmp community public123 authorization 'ro'",
		// RawNormalize: dates and times inside descriptions survive
		"set interfaces ethernet eth1 vif 302 description 'CORE: bdr1 link ATHENA 2026-11-28'",
		"set protocols bgp neighbor 192.0.2.1 description 'Transit: up since 2026-11-28 02:40:00'",
	} {
		if !strings.Contains(a, line+"\n") {
			t.Errorf("cleaned config is missing line:\n  %s\ngot:\n%s", line, a)
		}
	}

	c := d.Clean(strings.Replace(vyosConfig("$6$saltA$hashA", "apikeyA", "wgkeyA=", "bgpA"), "192.0.2.1", "192.0.2.2", -1))
	if c == a {
		t.Fatal("real changes must still be detected")
	}

	raw := d.CleanRaw(vyosConfig("$6$saltA$hashA", "apikeyA", "wgkeyA=", "bgpA"))
	for _, s := range []string{"hashA", "apikeyA", "wgkeyA=", "bgpA"} {
		if !strings.Contains(raw, s) {
			t.Errorf("CleanRaw dropped %q", s)
		}
	}
}

// Regression (rusted PR #14 review): PKI private keys, RADIUS keys under any
// service, values containing apostrophes, and URL credentials must all be
// masked, with no suffix of the secret left behind.
func TestVyOSMasksEverySecretShape(t *testing.T) {
	d, _ := Get("vyos")
	in := strings.Join([]string{
		"set pki key-pair kp1 private key 'MIIEvQIBADANBgkqhkiG9w0BAQEFAASC'",
		"set pki certificate web private key 'MIIEvgIBADANBgkqLEAKCERT'",
		"set pki openvpn shared-secret ovpn1 key 'b2c3d4LEAKOVPN'",
		"set service pppoe-server authentication radius server 192.0.2.5 key 'pppoeLEAK'",
		"set service ipoe-server authentication radius server 192.0.2.6 key 'ipoeLEAK'",
		"set system login user ops authentication otp key 'OTPLEAKBASE32'",
		"set system login radius server 192.0.2.9 key 'ab'cdLEAK'",
		"set system login user vyos authentication encrypted-password '$6$s$h'LEAK'",
		"set vpn ipsec authentication psk p1 secret 'it''s a LEAK'",
		"set system config-management commit-archive location 'sftp://backup:pw@LEAK@archive.example/cfg'",
		"set service monitoring telegraf influxdb authentication token 'TOKLEAK'",
		"set interfaces ethernet eth0 description 'the radius key lives elsewhere'",
		"set system login user vyos authentication public-keys centra key 'AAAAB3NzaC1yc2E'",
		"set system login user vyos authentication public-keys centra type 'ssh-rsa'",
	}, "\n") + "\n"
	out := d.Clean(in)
	if strings.Contains(out, "LEAK") {
		t.Errorf("secret material survived masking:\n%s", out)
	}
	for _, line := range []string{
		"set pki key-pair kp1 private key '<SECRET>'",
		"set pki certificate web private key '<SECRET>'",
		"set pki openvpn shared-secret ovpn1 key '<SECRET>'",
		"set service pppoe-server authentication radius server 192.0.2.5 key '<SECRET>'",
		"set service ipoe-server authentication radius server 192.0.2.6 key '<SECRET>'",
		"set system login user ops authentication otp key '<SECRET>'",
		"set system login radius server 192.0.2.9 key '<SECRET>'",
		"set system login user vyos authentication encrypted-password '<SECRET>'",
		"set vpn ipsec authentication psk p1 secret '<SECRET>'",
		"set system config-management commit-archive location 'sftp://backup:<SECRET>@archive.example/cfg'",
		"set service monitoring telegraf influxdb authentication token '<SECRET>'",
		// a quoted value that merely contains "key" is not a key
		"set interfaces ethernet eth0 description 'the radius key lives elsewhere'",
		// an SSH public key is kept
		"set system login user vyos authentication public-keys centra key 'AAAAB3NzaC1yc2E'",
		"set system login user vyos authentication public-keys centra type 'ssh-rsa'",
	} {
		if !strings.Contains(out, line+"\n") {
			t.Errorf("missing line:\n  %s\ngot:\n%s", line, out)
		}
	}
}

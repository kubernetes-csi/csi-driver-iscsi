/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package iscsilib

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func skipWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("test requires Unix executable scripts")
	}
}

func TestIscsiadmWrapperTimeout(t *testing.T) {
	skipWindows(t)
	manifest, err := os.ReadFile("../../deploy/csi-iscsi-node.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, script, ok := strings.Cut(string(manifest), "  iscsiadm: |\n")
	if !ok {
		t.Fatal("iscsiadm wrapper not found")
	}
	script, _, _ = strings.Cut(script, "\n---")
	script = strings.TrimPrefix(strings.ReplaceAll(script, "\n    ", "\n"), "    ")
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "iscsiadm")
	if err := os.WriteFile(wrapper, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "chroot"), []byte("#!/bin/sh\nexec sleep 4\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	start := time.Now()
	_, err = ExecWithTimeout(wrapper, nil, 100*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("wrapper timeout took %v and returned %v", time.Since(start), err)
	}
}

func TestParseSessionsWithAndWithoutIQNSuffix(t *testing.T) {
	sessions := parseSessions("tcp: [1] 192.0.2.1:3260,1 iqn.2026-01.com.example\n" +
		"tcp: [2] 192.0.2.2:3261,1 iqn.2026-01.com.example:storage\n")
	if len(sessions) != 2 || sessions[0].IQN != "iqn.2026-01.com.example" || sessions[1].IQN != "iqn.2026-01.com.example:storage" {
		t.Fatalf("unexpected sessions: %+v", sessions)
	}
}

func TestDisconnectPreservesPortalPorts(t *testing.T) {
	skipWindows(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "commands")
	t.Setenv("ISCSI_TEST_LOG", log)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$ISCSI_TEST_LOG\"\n"
	if err := os.WriteFile(filepath.Join(dir, "iscsiadm"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	Disconnect("iqn.test:target", []string{"192.0.2.1:3261", "192.0.2.1:3262"})
	output, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"-p 192.0.2.1:3261 -u", "-p 192.0.2.1:3262 -u", "-o delete"} {
		if !strings.Contains(string(output), want) {
			t.Errorf("missing %q in commands: %s", want, output)
		}
	}
}

func TestLogoutNoMatchingObjectsWithRemainingSession(t *testing.T) {
	skipWindows(t)
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := `#!/bin/sh
if [ "$2" = session ]; then
  echo 'tcp: [1] 127.0.0.1:3260,1 iqn.test'
  exit 0
fi
exit 21
`
	if err := os.WriteFile(filepath.Join(dir, "iscsiadm"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	if err := Logout("iqn.test", "storage.example:3260"); err == nil {
		t.Fatal("logout accepted a remaining session for the target")
	}
	if err := Logout("iqn.test", "127.0.0.2:3260"); err != nil {
		t.Fatalf("another portal's session prevented logout: %v", err)
	}
}

func TestLogoutRejectsInvalidSessionListing(t *testing.T) {
	skipWindows(t)
	for _, output := range []string{"", "malformed"} {
		t.Run(output, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("ISCSI_TEST_SESSIONS", output)
			script := "#!/bin/sh\nif [ \"$2\" = session ]; then printf '%s' \"$ISCSI_TEST_SESSIONS\"; exit 0; fi\nexit 21\n"
			if err := os.WriteFile(filepath.Join(dir, "iscsiadm"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			if err := Logout("iqn.test", "127.0.0.1:3260"); err == nil {
				t.Fatal("logout accepted an invalid session listing")
			}
		})
	}
}

func TestDeviceWWID(t *testing.T) {
	skipWindows(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "scsi_id"), []byte("#!/bin/sh\nprintf '%s' \"$SCSI_TEST_OUTPUT\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	device := Device{Name: "test", Type: "disk"}
	for _, tc := range []struct {
		name, output, want string
		wantError          bool
	}{
		{name: "with newline", output: "naa.123\n", want: "naa.123"},
		{name: "without newline", output: "naa.123", want: "naa.123"},
		{name: "empty", wantError: true},
		{name: "multiple identifiers", output: "naa.1\nnaa.2\n", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SCSI_TEST_OUTPUT", tc.output)
			got, err := device.WWID()
			if got != tc.want || (err != nil) != tc.wantError {
				t.Fatalf("WWID() = %q, %v; want %q, error %v", got, err, tc.want, tc.wantError)
			}
		})
	}
}

func TestLogoutNoMatchingObjectsPortalIdentity(t *testing.T) {
	skipWindows(t)
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := "#!/bin/sh\nif [ \"$2\" = session ]; then printf '%s\\n' \"$ISCSI_TEST_SESSIONS\"; exit 0; fi\nexit 21\n"
	if err := os.WriteFile(filepath.Join(dir, "iscsiadm"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, portal, session string
		wantError             bool
	}{
		{"hostname different port", "storage.example:3260", "192.0.2.1:3261", false},
		{"hostname same port", "storage.example:3260", "192.0.2.1:3260", true},
		{"hostname padded requested port", "storage.example:03260", "192.0.2.1:3260", true},
		{"hostname padded session port", "storage.example:3260", "192.0.2.1:03260", true},
		{"hostname differently padded ports", "storage.example:03260", "192.0.2.1:003260", true},
		{"hostname padded different port", "storage.example:03260", "192.0.2.1:03261", false},
		{"hostname empty requested port", "storage.example:", "192.0.2.1:3260", true},
		{"hostname nonnumeric requested port", "storage.example:invalid", "192.0.2.1:3260", true},
		{"hostname zero requested port", "storage.example:0", "192.0.2.1:3260", true},
		{"hostname out of range requested port", "storage.example:65536", "192.0.2.1:3260", true},
		{"hostname negative requested port", "storage.example:-1", "192.0.2.1:3260", true},
		{"hostname malformed requested portal", "storage.example:3260:3261", "192.0.2.1:3260", true},
		{"hostname padded maximum port", "storage.example:065535", "192.0.2.1:65535", true},
		{"hostname IPv6 different port", "storage.example:3260", "[2001:db8::1]:3261", false},
		{"hostname IPv6 same port", "storage.example:3260", "[2001:db8::1]:3260", true},
		{"hostname session different port", "storage.example:3260", "other.example:3261", false},
		{"hostname session same port", "storage.example:3260", "other.example:3260", true},
		{"hostname unspecified port", "storage.example", "192.0.2.1:3261", true},
		{"IPv4 different port", "192.0.2.1:3260", "192.0.2.1:3261", false},
		{"IPv4 same endpoint", "192.0.2.1:3260", "192.0.2.1:3260", true},
		{"IPv4 different address", "192.0.2.1:3260", "192.0.2.2:3260", false},
		{"IPv4 padded requested port", "192.0.2.1:03260", "192.0.2.1:3260", true},
		{"IPv4 padded session port", "192.0.2.1:3260", "192.0.2.1:03260", true},
		{"IPv4 different address padded port", "192.0.2.1:03260", "192.0.2.2:3260", false},
		{"IPv4 same address invalid requested port", "192.0.2.1:invalid", "192.0.2.1:3260", true},
		{"IPv4 different address invalid requested port", "192.0.2.1:invalid", "192.0.2.2:3260", false},
		{"IPv6 different port", "[2001:db8::1]:3260", "[2001:db8::1]:3261", false},
		{"IPv6 equivalent address", "[2001:db8::1]:3260", "[2001:0db8:0:0:0:0:0:1]:3260", true},
		{"IPv6 different address", "[2001:db8::1]:3260", "[2001:db8::2]:3260", false},
		{"IPv6 equivalent address padded port", "[2001:db8::1]:03260", "[2001:0db8:0:0:0:0:0:1]:3260", true},
		{"IPv6 different address padded port", "[2001:db8::1]:03260", "[2001:db8::2]:3260", false},
		{"invalid session portal", "storage.example:3260", "invalid", true},
		{"session unspecified port", "storage.example:3260", "192.0.2.1", true},
		{"session empty port", "storage.example:3260", "192.0.2.1:", true},
		{"session nonnumeric port", "storage.example:3260", "192.0.2.1:invalid", true},
		{"session zero port", "storage.example:3260", "192.0.2.1:0", true},
		{"session out of range port", "storage.example:3260", "192.0.2.1:65536", true},
		{"session negative port", "storage.example:3260", "192.0.2.1:-1", true},
		{"session maximum port", "storage.example:3260", "192.0.2.1:65535", false},
		{"different address with invalid port", "192.0.2.2:3260", "192.0.2.1:invalid", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ISCSI_TEST_SESSIONS", "tcp: [1] "+tc.session+",1 iqn.test")
			if err := Logout("iqn.test", tc.portal); (err != nil) != tc.wantError {
				t.Fatalf("Logout(%q), session %q: %v; want error %v", tc.portal, tc.session, err, tc.wantError)
			}
		})
	}
}

func TestDiscoverTargetCHAP(t *testing.T) {
	chap := Secrets{SecretsType: "chap", UserName: "user", Password: "pass"}
	tests := []struct {
		name            string
		chapDiscovery   bool
		chapSession     bool
		noSecrets       bool
		nodeExists      bool
		lookupFails     bool
		wantErr         bool
		wantNewNode     bool
		wantSessionAuth bool
	}{
		{name: "discovery CHAP only", chapDiscovery: true, wantNewNode: true},
		{name: "session CHAP only", chapSession: true, wantNewNode: true, wantSessionAuth: true},
		{name: "discovery and session CHAP", chapDiscovery: true, chapSession: true, wantNewNode: true, wantSessionAuth: true},
		{name: "session CHAP without secrets", chapSession: true, noSecrets: true},
		{name: "session CHAP with existing node record", chapSession: true, nodeExists: true, wantSessionAuth: true},
		{name: "discovery CHAP with existing node record", chapDiscovery: true, nodeExists: true},
		{name: "node record lookup fails", chapSession: true, lookupFails: true, wantErr: true},
	}
	noRecord, lookupTimeout := exitStatus(t, 21), context.DeadlineExceeded

	defer func(orig func(string, []string, time.Duration) ([]byte, error)) { execWithTimeout = orig }(execWithTimeout)

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var calls [][]string
			execWithTimeout = func(_ string, args []string, _ time.Duration) ([]byte, error) {
				calls = append(calls, args)
				if slices.Contains(args, "node") && !slices.Contains(args, "-o") {
					if test.lookupFails {
						return nil, lookupTimeout
					}
					if !test.nodeExists {
						return nil, noRecord
					}
				}
				return nil, nil
			}

			c := Connector{
				DoDiscovery:     true,
				DoCHAPDiscovery: test.chapDiscovery,
				DoCHAPSession:   test.chapSession,
			}
			if !test.noSecrets {
				c.DiscoverySecrets = chap
				c.SessionSecrets = chap
			}
			err := c.discoverTarget("iqn.2016-09.com.example:target", "default", "10.0.0.1:3260")
			if (err != nil) != test.wantErr {
				t.Fatalf("discoverTarget() error = %v, wantErr %v", err, test.wantErr)
			}

			newNode, sessionAuth := false, false
			for _, args := range calls {
				cmd := strings.Join(args, " ")
				if slices.Contains(args, "node") && strings.Contains(cmd, "discovery.sendtargets.auth.") {
					t.Errorf("discovery CHAP set on node record: iscsiadm %s", cmd)
				}
				if slices.Contains(args, "node") && strings.Contains(cmd, "-o new") {
					newNode = true
				}
				if slices.Contains(args, "node") && strings.Contains(cmd, "node.session.auth.username") {
					sessionAuth = true
					// Empty incoming credentials must still be written to clear old mutual-CHAP ones.
					if !slices.Contains(args, "node.session.auth.username_in") || !slices.Contains(args, "node.session.auth.password_in") {
						t.Errorf("incoming CHAP credentials not set: iscsiadm %s", cmd)
					}
				}
			}
			if newNode != test.wantNewNode {
				t.Errorf("node record created = %v, want %v", newNode, test.wantNewNode)
			}
			if sessionAuth != test.wantSessionAuth {
				t.Errorf("session CHAP set on node record = %v, want %v", sessionAuth, test.wantSessionAuth)
			}
		})
	}
}

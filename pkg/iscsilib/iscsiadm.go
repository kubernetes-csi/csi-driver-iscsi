/*
Copyright 2024 The Kubernetes Authors.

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
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"

	klog "k8s.io/klog/v2"
)

// Secrets provides optional iscsi security credentials (CHAP settings)
type Secrets struct {
	// SecretsType is the type of Secrets being utilized (currently we only impleemnent "chap"
	SecretsType string `json:"secretsType,omitempty"`
	// UserName is the configured iscsi user login
	UserName string `json:"userName"`
	// Password is the configured iscsi password
	Password string `json:"password"`
	// UserNameIn provides a specific input login for directional CHAP configurations
	UserNameIn string `json:"userNameIn,omitempty"`
	// PasswordIn provides a specific input password for directional CHAP configurations
	PasswordIn string `json:"passwordIn,omitempty"`
}

const (
	// DefaultLoginTimeout allows headroom over open-iscsi's default 120s login retry budget.
	DefaultLoginTimeout = 150 * time.Second
	// DefaultLogoutTimeout allows headroom over open-iscsi's default 15s logout timeout.
	DefaultLogoutTimeout = 30 * time.Second
	iscsiCommandTimeout  = 3 * time.Second
)

// CommandTimeouts bounds individual iscsiadm lifecycle commands, not an entire
// connection or CSI RPC. Zero values use the defaults. It does not change iscsid's
// own timeout/retry settings or cancel daemon work when the client times out.
type CommandTimeouts struct {
	Login  time.Duration
	Logout time.Duration
}

// Validate rejects negative durations; zero selects the library default.
func (timeouts CommandTimeouts) Validate() error {
	if timeouts.Login < 0 || timeouts.Logout < 0 {
		return errors.New("iSCSI login and logout timeouts must not be negative")
	}
	return nil
}

func iscsiCmd(args ...string) (string, error) {
	return iscsiCmdWithTimeout(iscsiCommandTimeout, args...)
}

// iscsiCmdWithTimeout takes an explicit operation budget. It never interprets
// argument values (including CHAP credentials) as timeout-selection options.
func iscsiCmdWithTimeout(timeout time.Duration, args ...string) (string, error) {
	stdout, err := execWithTimeout("iscsiadm", args, timeout)
	if !hasCHAPArguments(args) {
		iscsiadmDebug(string(stdout), err)
	}
	return string(stdout), err
}

func iscsiadmDebug(output string, cmdError error) {
	debugOutput := strings.ReplaceAll(output, "\n", "\\n")
	klog.V(2).Infof("Output of iscsiadm command: {output: %s}", debugOutput)
	if cmdError != nil {
		klog.V(2).Infof("Error message returned from iscsiadm command: %s", cmdError.Error())
	}
}

// ListInterfaces returns a list of all iscsi interfaces configured on the node
// along with the raw output in Response.StdOut we add the convenience of
// returning a list of entries found
func ListInterfaces() ([]string, error) {
	klog.V(2).Infof("Begin ListInterface...")
	out, err := iscsiCmd("-m", "iface", "-o", "show")
	return strings.Split(out, "\n"), err
}

// ShowInterface retrieves the details for the specified iscsi interface
// caller should inspect r.Err and use r.StdOut for interface details
func ShowInterface(iface string) (string, error) {
	klog.V(2).Infof("Begin ShowInterface...")
	out, err := iscsiCmd("-m", "iface", "-o", "show", "-I", iface)
	return out, err
}

// CreateDBEntry sets up a node entry for the specified tgt in the nodes iscsi nodes db
// Discovery CHAP is not set here: node records have no discovery.sendtargets.auth.* settings,
// so it is applied to the discoverydb record in Discoverydb instead.
func CreateDBEntry(tgtIQN, portal, iFace string, sessionSecrets Secrets) error {
	klog.V(2).Infof("Begin CreateDBEntry...")
	baseArgs := []string{"-m", "node", "-T", tgtIQN, "-p", portal}
	// "-o new" resets an existing record to iscsid.conf defaults, so only create a missing one.
	_, err := iscsiCmd(append(baseArgs, "-I", iFace)...)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 21 { // no matching node record
		if _, err = iscsiCmd(append(baseArgs, "-I", iFace, "-o", "new")...); err != nil {
			return err
		}
	} else if err != nil {
		return fmt.Errorf("failed to look up node record: %w", err)
	}

	if sessionSecrets.SecretsType == "chap" {
		klog.V(2).Infof("Setting CHAP Session...")
		err := createCHAPEntries(baseArgs, sessionSecrets, false)
		if err != nil {
			return err
		}
	}

	return err
}

// Discoverydb discovers the iscsi target
func Discoverydb(tp, iface string, discoverySecrets Secrets, chapDiscovery bool) error {
	klog.V(2).Infof("Begin Discoverydb...")
	baseArgs := []string{"-m", "discoverydb", "-t", "sendtargets", "-p", tp, "-I", iface}
	out, err := iscsiCmd(append(baseArgs, []string{"-o", "new"}...)...)
	if err != nil {
		return fmt.Errorf("failed to create new entry of target in discoverydb, output: %v, err: %w", out, err)
	}

	if chapDiscovery {
		if err := createCHAPEntries(baseArgs, discoverySecrets, true); err != nil {
			return err
		}
	}

	_, err = iscsiCmd(append(baseArgs, []string{"--discover"}...)...)
	if err != nil {
		// delete the discoverydb record
		_, _ = iscsiCmd(append(baseArgs, []string{"-o", "delete"}...)...)
		return fmt.Errorf("failed to discover targets at portal %s: %w", tp, err)
	}
	return nil
}

func createCHAPEntries(baseArgs []string, secrets Secrets, discovery bool) error {
	var args []string
	klog.V(2).Infof("Begin createCHAPEntries (discovery=%t)...", discovery)
	if discovery {
		args = append(baseArgs, []string{
			"-o", "update",
			"-n", "discovery.sendtargets.auth.authmethod", "-v", "CHAP",
			"-n", "discovery.sendtargets.auth.username", "-v", secrets.UserName,
			"-n", "discovery.sendtargets.auth.password", "-v", secrets.Password,
		}...)
		if secrets.UserNameIn != "" {
			args = append(args, []string{"-n", "discovery.sendtargets.auth.username_in", "-v", secrets.UserNameIn}...)
		}
		if secrets.PasswordIn != "" {
			args = append(args, []string{"-n", "discovery.sendtargets.auth.password_in", "-v", secrets.PasswordIn}...)
		}
	} else {
		args = append(baseArgs, []string{
			"-o", "update",
			"-n", "node.session.auth.authmethod", "-v", "CHAP",
			"-n", "node.session.auth.username", "-v", secrets.UserName,
			"-n", "node.session.auth.password", "-v", secrets.Password,
			// Set even when empty: an existing node record may still hold mutual-CHAP credentials.
			"-n", "node.session.auth.username_in", "-v", secrets.UserNameIn,
			"-n", "node.session.auth.password_in", "-v", secrets.PasswordIn,
		}...)
	}

	_, err := iscsiCmd(args...)
	if err != nil {
		return fmt.Errorf("failed to configure CHAP (discovery=%t): %w", discovery, err)
	}

	return nil
}

// GetSessions retrieves a list of current iscsi sessions on the node
func GetSessions() (string, error) {
	klog.V(2).Infof("Begin GetSessions...")
	out, err := iscsiCmd("-m", "session")
	return out, err
}

// Login performs an iscsi login for the specified target
func Login(tgtIQN, portal string) error {
	return (CommandTimeouts{}).LoginTarget(tgtIQN, portal)
}

// LoginTarget performs a target login with the configured login budget.
func (timeouts CommandTimeouts) LoginTarget(tgtIQN, portal string) error {
	if err := timeouts.Validate(); err != nil {
		return err
	}
	timeout := timeouts.Login
	if timeout == 0 {
		timeout = DefaultLoginTimeout
	}
	klog.V(2).Infof("Begin Login...")
	baseArgs := []string{"-m", "node", "-T", tgtIQN, "-p", portal}
	if _, err := iscsiCmdWithTimeout(timeout, append(baseArgs, []string{"-l"}...)...); err != nil {
		// A failed or interrupted login can leave a live session. Keep its node
		// record so that a subsequent retry can inspect and manage that session.
		return fmt.Errorf("failed to login to target %s at portal %s: %w", tgtIQN, portal, err)
	}
	return nil
}

// Logout logs out the specified target
func Logout(tgtIQN, portal string) error {
	return (CommandTimeouts{}).LogoutTarget(tgtIQN, portal)
}

// LogoutTarget logs out a target with the configured logout budget.
func (timeouts CommandTimeouts) LogoutTarget(tgtIQN, portal string) error {
	if err := timeouts.Validate(); err != nil {
		return err
	}
	timeout := timeouts.Logout
	if timeout == 0 {
		timeout = DefaultLogoutTimeout
	}
	klog.V(2).Infof("Begin Logout...")
	args := []string{"-m", "node", "-T", tgtIQN, "-p", portal, "-u"}
	_, err := iscsiCmdWithTimeout(timeout, args...)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 21 {
		output, sessionErr := GetSessions()
		var sessionExit *exec.ExitError
		if errors.As(sessionErr, &sessionExit) && sessionExit.ExitCode() == 21 {
			return nil
		}
		if sessionErr != nil {
			return fmt.Errorf("logout from %s failed: %v; checking sessions: %w", portal, err, sessionErr)
		}
		if strings.TrimSpace(output) == "" {
			return fmt.Errorf("logout from %s: empty session listing", portal)
		}
		for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 4 || !strings.Contains(fields[2], ",") {
				return fmt.Errorf("logout from %s: invalid session listing", portal)
			}
			if fields[3] == tgtIQN {
				host, port, splitErr := net.SplitHostPort(portal)
				if splitErr != nil {
					host = portal
				}
				sessionPortal, _, _ := strings.Cut(fields[2], ",")
				sessionHost, sessionPort, sessionErr := net.SplitHostPort(sessionPortal)
				sessionPortNumber, portErr := strconv.ParseUint(sessionPort, 10, 16)
				if sessionErr != nil || portErr != nil || sessionPortNumber == 0 {
					return fmt.Errorf("logout from %s: invalid session portal %q", portal, sessionPortal)
				}
				ip, sessionIP := net.ParseIP(host), net.ParseIP(sessionHost)
				portNumber, requestedPortErr := strconv.ParseUint(port, 10, 16)
				// Only a valid explicit port mismatch rules out this session when a
				// hostname cannot be compared to the numeric session address.
				// Compare numeric ports so different zero padding still matches.
				if (splitErr == nil && requestedPortErr == nil && portNumber != 0 && portNumber != sessionPortNumber) || (ip != nil && sessionIP != nil && !ip.Equal(sessionIP)) {
					continue
				}
				return fmt.Errorf("logout from %s returned no matching session, but target %s still has a session", portal, tgtIQN)
			}
		}
		klog.Infof("No matching iSCSI session for %s at %s", tgtIQN, portal)
		return nil
	}
	if err != nil {
		return fmt.Errorf("logout from %s failed: %w", portal, err)
	}
	return nil
}

// DeleteDBEntry deletes the iscsi db entry for the specified target
func DeleteDBEntry(tgtIQN string) error {
	klog.V(2).Infof("Begin DeleteDBEntry...")
	args := []string{"-m", "node", "-T", tgtIQN, "-o", "delete"}
	_, err := iscsiCmd(args...)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 21 {
		return nil
	}
	return err
}

// DeleteIFace delete the iface
func DeleteIFace(iface string) error {
	klog.V(2).Infof("Begin DeleteIFace...")
	_, err := iscsiCmd([]string{"-m", "iface", "-I", iface, "-o", "delete"}...)
	return err
}

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package openbao

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestOpenBaoNamespaceE2E exercises the real OpenBao server (ghcr.io/openbao/openbao:2.5.5)
// to verify apeirora/showroom#943 AC #6 end-to-end:
//   - default account namespace (kcp_orgs_showroom_team-a/sub_kms) with namespace-admin AppRole (no sudo!)
//   - explicit override namespace (kcp_orgs_showroom_team-a/sub_override) taking precedence
//   - real Transit encrypt/decrypt using the per-cluster least-privilege host AppRole token
//   - cross-account & cross-cluster isolation enforced natively by OpenBao (400/403)
//   - clean teardown of secret IDs, per-cluster AppRole, and per-cluster ACL policy while retaining the Transit key
//
// Run explicitly with: OPENBAO_E2E=1 go test -v -run TestOpenBaoNamespaceE2E ./internal/openbao
func TestOpenBaoNamespaceE2E(t *testing.T) {
	if os.Getenv("OPENBAO_E2E") != "1" {
		t.Skip("set OPENBAO_E2E=1 to run against a real OpenBao container")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Pick a free local port for OpenBao TLS listener.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	container := fmt.Sprintf("sc-943-e2e-%d", time.Now().UnixNano())
	rootToken := "root-e2e-token-943"
	img := os.Getenv("OPENBAO_IMAGE")
	if img == "" {
		img = "ghcr.io/openbao/openbao:2.5.5"
	}

	cmd := exec.CommandContext(ctx, "docker", "run", "-d", "--rm",
		"--name", container,
		"-p", fmt.Sprintf("127.0.0.1:%d:8200", port),
		"-e", "BAO_DEV_ROOT_TOKEN_ID="+rootToken,
		img, "server", "-dev", "-dev-tls", "-dev-tls-cert-dir=/tmp", "-dev-listen-address=0.0.0.0:8200")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("start openbao container: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", container).Run()
	})

	// Wait for dev-tls CA certificate and copy it locally.
	caPath := filepath.Join(t.TempDir(), "vault-ca.pem")
	var caPEM []byte
	for i := 0; i < 40; i++ {
		out, err := exec.CommandContext(ctx, "docker", "exec", container, "cat", "/tmp/vault-ca.pem").Output()
		if err == nil && len(out) > 0 {
			caPEM = out
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if len(caPEM) == 0 {
		t.Fatal("timed out waiting for OpenBao dev-tls CA cert")
	}
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("failed to parse OpenBao CA PEM")
	}
	httpClient := &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost"}},
	}
	addr := fmt.Sprintf("https://127.0.0.1:%d", port)

	baoReq := func(method, ns, token, path string, body any, extraHeaders map[string]string) (int, map[string]any) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, addr+"/v1/"+path, rd)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("X-Vault-Token", token)
		}
		if ns != "" {
			req.Header.Set("X-Vault-Namespace", ns)
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatalf("openbao %s %s (ns=%q): %v", method, path, ns, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &out)
		}
		return resp.StatusCode, out
	}

	// Wait for OpenBao health endpoint (tolerate transient transport errors while listening).
	healthy := false
	var lastHealthErr error
	var lastHealthCode int
	for i := 0; i < 30; i++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr+"/v1/sys/health", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := httpClient.Do(req)
		if err == nil {
			lastHealthCode = resp.StatusCode
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				healthy = true
				break
			}
			lastHealthErr = nil
		} else {
			lastHealthErr = err
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !healthy {
		t.Fatalf("timed out waiting for OpenBao health (lastCode=%d, lastErr=%v)", lastHealthCode, lastHealthErr)
	}

	// Provision three namespaces mimicking openbao-kcp-operator v0.5.0:
	//   - kcp_orgs_showroom_team-a/sub_kms      (team-a default)
	//   - kcp_orgs_showroom_team-a/sub_override (team-a explicit override)
	//   - kcp_orgs_showroom_team-b/sub_kms      (team-b isolated account)
	// Each gets namespace-admin policy WITHOUT sudo (matching Showroom deployment.yaml!).
	provisionTenantNS := func(parent, sub string) (fullNS, roleID, secretID string) {
		t.Helper()
		if code, out := baoReq(http.MethodPost, "", rootToken, "sys/namespaces/"+parent, nil, nil); code != 200 && code != 204 && code != 400 {
			t.Fatalf("create parent ns %s: HTTP %d %v", parent, code, out)
		}
		if code, out := baoReq(http.MethodPost, parent, rootToken, "sys/namespaces/"+sub, nil, nil); code != 200 && code != 204 {
			t.Fatalf("create child ns %s/%s: HTTP %d %v", parent, sub, code, out)
		}
		fullNS = parent + "/" + sub
		// Declarative transit secret engine (matching openbao-kcp-operator spec.secretEngines)
		if code, out := baoReq(http.MethodPost, fullNS, rootToken, "sys/mounts/transit", map[string]any{"type": "transit"}, nil); code != 200 && code != 204 {
			t.Fatalf("mount transit in %s: HTTP %d %v", fullNS, code, out)
		}
		// Admin policy without sudo (exact match to --admin-policy-privileges=create,read,update,delete,list)
		if code, out := baoReq(http.MethodPut, fullNS, rootToken, "sys/policies/acl/namespace-admin", map[string]any{
			"policy": `path "*" { capabilities = ["create", "read", "update", "delete", "list"] }`,
		}, nil); code != 200 && code != 204 {
			t.Fatalf("put namespace-admin policy in %s: HTTP %d %v", fullNS, code, out)
		}
		// Enable approle auth mount and namespace-admin role
		if code, out := baoReq(http.MethodPost, fullNS, rootToken, "sys/auth/approle", map[string]any{"type": "approle"}, nil); code != 200 && code != 204 {
			t.Fatalf("enable approle in %s: HTTP %d %v", fullNS, code, out)
		}
		if code, out := baoReq(http.MethodPost, fullNS, rootToken, "auth/approle/role/namespace-admin", map[string]any{
			"token_policies": []string{"namespace-admin"},
			"token_ttl":      "1h",
		}, nil); code != 200 && code != 204 {
			t.Fatalf("create namespace-admin role in %s: HTTP %d %v", fullNS, code, out)
		}
		code, out := baoReq(http.MethodGet, fullNS, rootToken, "auth/approle/role/namespace-admin/role-id", nil, nil)
		if code != 200 {
			t.Fatalf("read role-id in %s: HTTP %d %v", fullNS, code, out)
		}
		roleID = out["data"].(map[string]any)["role_id"].(string)
		code, out = baoReq(http.MethodPost, fullNS, rootToken, "auth/approle/role/namespace-admin/secret-id", nil, nil)
		if code != 200 {
			t.Fatalf("create secret-id in %s: HTTP %d %v", fullNS, code, out)
		}
		secretID = out["data"].(map[string]any)["secret_id"].(string)
		return fullNS, roleID, secretID
	}

	nsDefault, ridDef, sidDef := provisionTenantNS("kcp_orgs_showroom_team-a", "sub_kms")
	nsOverride, ridOvr, sidOvr := provisionTenantNS("kcp_orgs_showroom_team-a", "sub_override")
	nsTeamB, _, _ := provisionTenantNS("kcp_orgs_showroom_team-b", "sub_kms")

	exerciseClusterEncryption := func(ns, rid, sid, clusterName, plaintext string) (hostToken string, cleanup func()) {
		t.Helper()
		policyName := "sc-kms-plugin-" + clusterName
		cl, err := New(Config{
			Address:      addr,
			Namespace:    ns,
			TransitMount: "transit",
			ApproleMount: "approle",
			PluginPolicy: policyName,
			CAFile:       caPath,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := cl.LoginAppRole(ctx, rid, sid); err != nil {
			t.Fatalf("LoginAppRole in %s: %v", ns, err)
		}
		ver, err := cl.EnsureTransitKey(ctx, clusterName, 24*time.Hour)
		if err != nil || ver < 1 {
			t.Fatalf("EnsureTransitKey in %s: ver=%d err=%v", ns, ver, err)
		}
		if err := cl.EnsurePluginPolicy(ctx, policyName, clusterName); err != nil {
			t.Fatalf("EnsurePluginPolicy in %s (must work without sudo!): %v", ns, err)
		}
		if err := cl.EnsureRole(ctx, clusterName); err != nil {
			t.Fatalf("EnsureRole in %s: %v", ns, err)
		}
		hostRoleID, err := cl.RoleID(ctx, clusterName)
		if err != nil {
			t.Fatalf("RoleID in %s: %v", ns, err)
		}
		wrapTok, err := cl.MintWrappedSecretID(ctx, clusterName, map[string]string{"host": "cp-0"})
		if err != nil {
			t.Fatalf("MintWrappedSecretID in %s: %v", ns, err)
		}

		// Control-plane host unwraps its SecretID and logs in as the per-cluster plugin role.
		code, unwrapped := baoReq(http.MethodPost, ns, wrapTok, "sys/wrapping/unwrap", nil, nil)
		if code != 200 {
			t.Fatalf("unwrap secret-id in %s: HTTP %d %v", ns, code, unwrapped)
		}
		udata := unwrapped["data"].(map[string]any)
		hostSecretID := udata["secret_id"].(string)
		accessor := udata["secret_id_accessor"].(string)

		code, loginResp := baoReq(http.MethodPost, ns, "", "auth/approle/login", map[string]any{
			"role_id":   hostRoleID,
			"secret_id": hostSecretID,
		}, nil)
		if code != 200 {
			t.Fatalf("host approle login in %s: HTTP %d %v", ns, code, loginResp)
		}
		hostToken = loginResp["auth"].(map[string]any)["client_token"].(string)

		// Encrypt and decrypt a synthetic Secret seed through OpenBao Transit in the selected namespace.
		b64Plain := base64.StdEncoding.EncodeToString([]byte(plaintext))
		code, encResp := baoReq(http.MethodPost, ns, hostToken, "transit/encrypt/"+clusterName, map[string]any{"plaintext": b64Plain}, nil)
		if code != 200 {
			t.Fatalf("transit encrypt in %s: HTTP %d %v", ns, code, encResp)
		}
		ciphertext := encResp["data"].(map[string]any)["ciphertext"].(string)
		if !strings.HasPrefix(ciphertext, "vault:v1:") || strings.Contains(ciphertext, plaintext) {
			t.Fatalf("unexpected ciphertext: %q", ciphertext)
		}
		code, decResp := baoReq(http.MethodPost, ns, hostToken, "transit/decrypt/"+clusterName, map[string]any{"ciphertext": ciphertext}, nil)
		if code != 200 {
			t.Fatalf("transit decrypt in %s: HTTP %d %v", ns, code, decResp)
		}
		gotPlain, err := base64.StdEncoding.DecodeString(decResp["data"].(map[string]any)["plaintext"].(string))
		if err != nil || string(gotPlain) != plaintext {
			t.Fatalf("decrypted plaintext mismatch: got %q, want %q", gotPlain, plaintext)
		}

		return hostToken, func() {
			if err := cl.DestroySecretIDAccessor(ctx, clusterName, accessor); err != nil {
				t.Fatalf("DestroySecretIDAccessor: %v", err)
			}
			if err := cl.DeleteRole(ctx, clusterName); err != nil {
				t.Fatalf("DeleteRole: %v", err)
			}
			if err := cl.DeletePolicy(ctx, policyName); err != nil {
				t.Fatalf("DeletePolicy: %v", err)
			}
			_ = cl.RevokeSelf(ctx)
		}
	}

	// 1. Default account namespace: create key, encrypt, decrypt.
	hostTokDef, cleanupDef := exerciseClusterEncryption(nsDefault, ridDef, sidDef, "acct_cluster-default", "secret-seed-default")

	// 2. Explicit override namespace: create key, encrypt, decrypt; confirm key does NOT exist in default namespace!
	_, cleanupOvr := exerciseClusterEncryption(nsOverride, ridOvr, sidOvr, "acct_cluster-override", "secret-seed-override")
	if code, _ := baoReq(http.MethodGet, nsDefault, rootToken, "transit/keys/acct_cluster-override", nil, nil); code != 404 {
		t.Fatalf("override cluster key leaked into default namespace: HTTP %d", code)
	}

	// 3. Cross-account isolation: team-a credentials MUST be rejected against team-b's namespace!
	clCross, err := New(Config{Address: addr, Namespace: nsTeamB, TransitMount: "transit", ApproleMount: "approle", CAFile: caPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := clCross.LoginAppRole(ctx, ridDef, sidDef); !IsPermissionDenied(err) {
		t.Fatalf("expected team-a AppRole login into team-b namespace to be denied, got %v", err)
	}

	// 4. Least-privilege host token isolation: host token in nsDefault CANNOT encrypt in nsOverride or read policies!
	if code, _ := baoReq(http.MethodPost, nsOverride, hostTokDef, "transit/encrypt/acct_cluster-override",
		map[string]any{"plaintext": base64.StdEncoding.EncodeToString([]byte("probe"))}, nil); code != 403 {
		t.Fatalf("host token from default namespace must be denied in override namespace, got HTTP %d", code)
	}
	if code, _ := baoReq(http.MethodGet, nsDefault, hostTokDef, "sys/policies/acl", nil, nil); code != 403 {
		t.Fatalf("host token must not read ACL policies, got HTTP %d", code)
	}

	// 5. Cleanup destroys role & policy while retaining the Transit key for etcd snapshot restores.
	cleanupDef()
	cleanupOvr()
	if code, _ := baoReq(http.MethodGet, nsDefault, rootToken, "transit/keys/acct_cluster-default", nil, nil); code != 200 {
		t.Fatalf("Transit key must be retained after cleanup for snapshot restore, got HTTP %d", code)
	}
	if code, _ := baoReq(http.MethodGet, nsDefault, rootToken, "auth/approle/role/acct_cluster-default", nil, nil); code != 404 {
		t.Fatalf("cluster AppRole must be deleted on cleanup, got HTTP %d", code)
	}
	if code, _ := baoReq(http.MethodGet, nsDefault, rootToken, "sys/policies/acl/sc-kms-plugin-acct_cluster-default", nil, nil); code != 404 {
		t.Fatalf("per-cluster ACL policy must be deleted on cleanup, got HTTP %d", code)
	}
}

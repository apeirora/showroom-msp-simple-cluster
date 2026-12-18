/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/apeirora/showroom-msp-simple-cluster/simple-cluster-operator-ubuntu/api/v1alpha1"
	"github.com/apeirora/showroom-msp-simple-cluster/simple-cluster-operator-ubuntu/internal/openbao"
	"github.com/apeirora/showroom-msp-simple-cluster/simple-cluster-operator-ubuntu/internal/secretpolicy"
)

func TestBeginAndCleanupEncryptionWithAccountNamespaceAndAppRoleSecret(t *testing.T) {
	ctx := context.Background()
	var seenNamespace, createdPolicy, deletedPolicy, deletedRole string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v1/")
		seenNamespace = r.Header.Get("X-Vault-Namespace")
		write := func(code int, v any) {
			w.WriteHeader(code)
			if v != nil {
				_ = json.NewEncoder(w).Encode(v)
			}
		}
		if seenNamespace != "kcp_orgs_showroom_team-a/sub_kms" {
			write(400, map[string]any{"errors": []string{"invalid role or secret ID"}})
			return
		}
		switch {
		case r.Method == http.MethodPost && path == "auth/approle/login":
			write(200, map[string]any{"auth": map[string]any{"client_token": "hvs.tenant-a"}})
		case r.Method == http.MethodPost && path == "auth/token/revoke-self":
			write(204, nil)
		case r.Method == http.MethodPost && strings.HasPrefix(path, "transit/keys/"):
			write(204, nil)
		case r.Method == http.MethodGet && strings.HasPrefix(path, "transit/keys/"):
			write(200, map[string]any{"data": map[string]any{"latest_version": float64(1), "exportable": false, "soft_deleted": false}})
		case r.Method == http.MethodPut && strings.HasPrefix(path, "sys/policies/acl/"):
			createdPolicy = strings.TrimPrefix(path, "sys/policies/acl/")
			write(204, nil)
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "sys/policies/acl/"):
			deletedPolicy = strings.TrimPrefix(path, "sys/policies/acl/")
			write(204, nil)
		case r.Method == http.MethodPost && strings.HasPrefix(path, "auth/approle/role/") && !strings.HasSuffix(path, "/secret-id"):
			write(204, nil)
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/role-id"):
			write(200, map[string]any{"data": map[string]any{"role_id": "host-role-id-1"}})
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "auth/approle/role/"):
			deletedRole = strings.TrimPrefix(path, "auth/approle/role/")
			write(204, nil)
		default:
			write(404, map[string]any{"errors": []string{"no handler for route"}})
		}
	}))
	t.Cleanup(srv.Close)

	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}

	cluster := encryptedFixture()
	cluster.Spec.Encryption.Provider.Namespace = "kcp_orgs_showroom_team-a/sub_kms"
	cluster.Spec.Encryption.Provider.TransitMount = "transit"
	cluster.Spec.Encryption.Provider.ApproleMount = "approle"
	cluster.Spec.Encryption.Provider.CredentialsSecretRef = &api.OpenBaoCredentialsSecretRef{Name: "kms-approle"}

	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "kms-approle", Namespace: cluster.Namespace},
		Data: map[string][]byte{
			"role-id":   []byte("tenant-role-id"),
			"secret-id": []byte("tenant-secret-id"),
		},
	}

	scheme := testScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster, sec).Build()
	r := &UbuntuClusterReconciler{
		Client:       cl,
		Scheme:       scheme,
		SecretPolicy: secretpolicy.Policy{},
		OpenBao: openbao.Config{
			Address:   srv.URL,
			Namespace: "simple-cluster", // platform default must NOT be used
			CAFile:    ca,
		},
	}

	sess, res, err := r.beginEncryption(ctx, cluster)
	if res != nil || err != nil || sess == nil {
		t.Fatalf("beginEncryption failed: sess=%v res=%v err=%v", sess, res, err)
	}
	sess.close(ctx)

	if seenNamespace != "kcp_orgs_showroom_team-a/sub_kms" {
		t.Fatalf("OpenBao saw namespace %q, want account namespace", seenNamespace)
	}
	wantPolicy := "sc-kms-plugin-" + kmsObjectName(cluster)
	if createdPolicy != wantPolicy {
		t.Fatalf("createdPolicy=%q, want %q", createdPolicy, wantPolicy)
	}

	var stored api.UbuntuCluster
	if err := cl.Get(ctx, client.ObjectKeyFromObject(cluster), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Encryption == nil ||
		stored.Status.Encryption.Namespace != "kcp_orgs_showroom_team-a/sub_kms" ||
		stored.Status.Encryption.PolicyName != wantPolicy {
		t.Fatalf("unexpected encryption status: %+v", stored.Status.Encryption)
	}

	// Cleanup must delete both the per-cluster role and per-cluster ACL policy.
	if err := r.cleanupEncryption(ctx, &stored); err != nil {
		t.Fatalf("cleanupEncryption: %v", err)
	}
	if deletedRole != kmsObjectName(cluster) || deletedPolicy != wantPolicy {
		t.Fatalf("cleanup deleted role=%q policy=%q, want role=%q policy=%q", deletedRole, deletedPolicy, kmsObjectName(cluster), wantPolicy)
	}
}

func TestBeginEncryptionFailsClosedOnAccessDeniedAndUnavailableNamespace(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ns := r.Header.Get("X-Vault-Namespace")
		w.WriteHeader(func() int {
			if ns == "kcp_orgs_showroom_team-b" {
				return http.StatusBadRequest
			}
			return http.StatusNotFound
		}())
		if ns == "kcp_orgs_showroom_team-b" {
			_ = json.NewEncoder(w).Encode(map[string]any{"errors": []string{"invalid role or secret ID"}})
		} else {
			_ = json.NewEncoder(w).Encode(map[string]any{"errors": []string{"namespace not found"}})
		}
	}))
	t.Cleanup(srv.Close)

	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name       string
		namespace  string
		wantReason string
	}{
		{"cross-account denied", "kcp_orgs_showroom_team-b", "OpenBaoAccessDenied"},
		{"missing namespace unavailable", "kcp_orgs_showroom_missing", "OpenBaoNamespaceUnavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := encryptedFixture()
			cluster.Spec.Encryption.Provider.Namespace = tc.namespace
			cluster.Spec.Encryption.Provider.ApproleMount = "approle"
			cluster.Spec.Encryption.Provider.CredentialsSecretRef = &api.OpenBaoCredentialsSecretRef{Name: "kms-approle"}
			sec := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "kms-approle", Namespace: cluster.Namespace},
				Data:       map[string][]byte{"role-id": []byte("r"), "secret-id": []byte("s")},
			}
			scheme := testScheme(t)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster, sec).Build()
			r := &UbuntuClusterReconciler{
				Client:       cl,
				Scheme:       scheme,
				SecretPolicy: secretpolicy.Policy{},
				OpenBao:      openbao.Config{Address: srv.URL, Namespace: "simple-cluster", CAFile: ca},
			}
			sess, res, err := r.beginEncryption(ctx, cluster)
			if sess != nil || res == nil || err != nil {
				t.Fatalf("expected fail-closed result, got sess=%v res=%v err=%v", sess, res, err)
			}
			var stored api.UbuntuCluster
			if err := cl.Get(ctx, client.ObjectKeyFromObject(cluster), &stored); err != nil {
				t.Fatal(err)
			}
			if stored.Status.Phase != api.PhaseFailed {
				t.Fatalf("expected Phase=Failed, got %s", stored.Status.Phase)
			}
			cond := apimeta.FindStatusCondition(stored.Status.Conditions, api.ConditionEncryptionReady)
			if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != tc.wantReason {
				t.Fatalf("expected EncryptionReady reason=%s, got %+v", tc.wantReason, cond)
			}
		})
	}
}

func TestFailEncryptionPersistsFalseOverStaleEncryptedCondition(t *testing.T) {
	ctx := context.Background()
	cluster := encryptedFixture()
	cluster.Status.Phase = api.PhaseFailed
	cluster.Status.Message = "Failed: OpenBaoAccessDenied: permission denied"
	cluster.Status.Conditions = []metav1.Condition{
		{Type: api.ConditionEncryptionReady, Status: metav1.ConditionTrue, Reason: "Encrypted", Message: "stale encrypted"},
		{Type: api.ConditionError, Status: metav1.ConditionTrue, Reason: "OpenBaoAccessDenied", Message: "permission denied"},
		{Type: api.ConditionReady, Status: metav1.ConditionFalse, Reason: "OpenBaoAccessDenied", Message: "permission denied"},
	}

	scheme := testScheme(t)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster).Build()
	r := &UbuntuClusterReconciler{Client: cl, Scheme: scheme}

	if _, err := r.failEncryption(ctx, cluster, "OpenBaoAccessDenied", "permission denied"); err != nil {
		t.Fatalf("failEncryption: %v", err)
	}

	var stored api.UbuntuCluster
	if err := cl.Get(ctx, client.ObjectKeyFromObject(cluster), &stored); err != nil {
		t.Fatal(err)
	}
	cond := apimeta.FindStatusCondition(stored.Status.Conditions, api.ConditionEncryptionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "OpenBaoAccessDenied" {
		t.Fatalf("expected EncryptionReady=False/OpenBaoAccessDenied persisted, got %+v", cond)
	}
}

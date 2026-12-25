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
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	showroomv1alpha1 "github.com/apeirora/showroom-msp-simple-cluster/simple-cluster-operator/api/v1alpha1"
	"github.com/apeirora/showroom-msp-simple-cluster/simple-cluster-operator/internal/target"
)

func TestValidateOpenBaoNamespacePath(t *testing.T) {
	root := discoveredOpenBaoNamespace{
		Name:         "team-a",
		ResolvedPath: "kcp_orgs_showroom_team-a",
	}
	child := discoveredOpenBaoNamespace{
		Name:         "kms",
		ParentName:   "team-a",
		SubName:      "kms",
		ResolvedPath: "kcp_orgs_showroom_team-a/sub_kms",
	}
	byName := map[string]discoveredOpenBaoNamespace{"team-a": root, "kms": child}

	if err := validateOpenBaoNamespacePath(root, byName); err != nil {
		t.Fatalf("valid root path rejected: %v", err)
	}
	if err := validateOpenBaoNamespacePath(child, byName); err != nil {
		t.Fatalf("valid child path rejected: %v", err)
	}

	// Forged status targeting platform namespace or traversal must be rejected.
	for _, bad := range []discoveredOpenBaoNamespace{
		{Name: "forged-platform", ResolvedPath: "simple-cluster"},
		{Name: "forged-traversal", ResolvedPath: "kcp_orgs_showroom_team-a/../kcp_orgs_showroom_team-b"},
		{Name: "forged-slash", ResolvedPath: "/kcp_orgs_showroom_team-a"},
		{Name: "forged-child", ParentName: "team-a", SubName: "kms", ResolvedPath: "kcp_orgs_showroom_team-b/sub_kms"},
		{Name: "missing-parent", ParentName: "ghost", SubName: "kms", ResolvedPath: "kcp_orgs_showroom_team-a/sub_kms"},
	} {
		if err := validateOpenBaoNamespacePath(bad, byName); err == nil {
			t.Errorf("expected forged path %+v to fail validation", bad)
		}
	}
}

func TestResolveOpenBaoTransitMount(t *testing.T) {
	// Declarative control with ready transit engine succeeds (prefers simplecluster-kms > transit).
	ns := discoveredOpenBaoNamespace{
		Name:                "kms",
		SecretEngineControl: true,
		SpecTransitMounts:   []string{"transit", "simplecluster-kms"},
		ReadyTransitMounts:  []string{"transit", "simplecluster-kms"},
	}
	got, err := resolveOpenBaoTransitMount(ns)
	if err != nil || got != "simplecluster-kms" {
		t.Fatalf("got (%q, %v), want (simplecluster-kms, nil)", got, err)
	}

	// Declarative control without a declared+ready transit mount fails closed so
	// openbao-kcp-operator never unmounts an operator-created engine.
	nsNoTransit := discoveredOpenBaoNamespace{
		Name:                "kms",
		SecretEngineControl: true,
		SpecTransitMounts:   nil,
		ReadyTransitMounts:  []string{"transit"},
	}
	if _, err := resolveOpenBaoTransitMount(nsNoTransit); err == nil {
		t.Fatal("expected secretEngineControl=true without declared transit to fail closed")
	}

	// Non-declarative control allows configured default ("") when none reported yet.
	nsManual := discoveredOpenBaoNamespace{Name: "kms", SecretEngineControl: false}
	if got, err := resolveOpenBaoTransitMount(nsManual); err != nil || got != "" {
		t.Fatalf("got (%q, %v), want (\"\", nil)", got, err)
	}
}

type fakeAccountKCP struct {
	bindings          []map[string]any
	openBaoNamespaces []map[string]any
	secrets           map[string]map[string]any // "ns/name" -> Secret object
}

func (f *fakeAccountKCP) newTargetClient(t *testing.T) *target.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/apis/apis.kcp.io/v1alpha2/apibindings":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"apiVersion": "apis.kcp.io/v1alpha2",
				"kind":       "APIBindingList",
				"items":      f.bindings,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/apis/openbao.apeiro.dev/v1/openbaonamespaces":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"apiVersion": "openbao.apeiro.dev/v1",
				"kind":       "OpenBaoNamespaceList",
				"items":      f.openBaoNamespaces,
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/"):
			// /api/v1/namespaces/<ns>/secrets/<name>
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/"), "/")
			if len(parts) == 3 && parts[1] == "secrets" {
				if sec, ok := f.secrets[parts[0]+"/"+parts[2]]; ok {
					_ = json.NewEncoder(w).Encode(sec)
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"apiVersion": "v1",
				"kind":       "Status",
				"status":     "Failure",
				"reason":     "NotFound",
				"code":       404,
				"message":    "secret not found",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"apiVersion": "v1",
				"kind":       "Status",
				"status":     "Failure",
				"reason":     "NotFound",
				"code":       404,
				"message":    "unexpected path " + r.URL.Path,
			})
		}
	}))
	t.Cleanup(srv.Close)

	dyn, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	mapper := restmapper.NewDiscoveryRESTMapper([]*restmapper.APIGroupResources{
		{
			Group: metav1.APIGroup{
				Name:             "apis.kcp.io",
				PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "apis.kcp.io/v1alpha2", Version: "v1alpha2"},
				Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "apis.kcp.io/v1alpha2", Version: "v1alpha2"}},
			},
			VersionedResources: map[string][]metav1.APIResource{
				"v1alpha2": {{Name: "apibindings", Namespaced: false, Kind: "APIBinding"}},
			},
		},
		{
			Group: metav1.APIGroup{
				Name:             "openbao.apeiro.dev",
				PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "openbao.apeiro.dev/v1", Version: "v1"},
				Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "openbao.apeiro.dev/v1", Version: "v1"}},
			},
			VersionedResources: map[string][]metav1.APIResource{
				"v1": {{Name: "openbaonamespaces", Namespaced: false, Kind: "OpenBaoNamespace"}},
			},
		},
		{
			Group: metav1.APIGroup{
				Name:             "",
				PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "v1", Version: "v1"},
				Versions:         []metav1.GroupVersionForDiscovery{{GroupVersion: "v1", Version: "v1"}},
			},
			VersionedResources: map[string][]metav1.APIResource{
				"v1": {{Name: "secrets", Namespaced: true, Kind: "Secret"}},
			},
		},
	})
	return &target.Client{
		ProviderIdentity: "sc-id-1",
		Dynamic:          dyn,
		Mapper:           mapper,
		AccountParent: &showroomv1alpha1.AccountTargetStatus{
			Cluster:   "acct-team-a",
			Namespace: "default",
			Name:      "demo",
			UID:       "uid-1",
			Mode:      target.AccountMode,
		},
	}
}

func standardAccountBindings(acceptOpenBao bool) []map[string]any {
	state := "Accepted"
	if !acceptOpenBao {
		state = "Rejected"
	}
	applied := []any{}
	if acceptOpenBao {
		applied = []any{map[string]any{
			"group":        "openbao.apeiro.dev",
			"resource":     "openbaonamespaces",
			"identityHash": "ob-id-1",
			"verbs":        []any{"get", "list", "watch"},
			"selector":     map[string]any{"matchAll": true},
		}}
	}
	boundConds := []any{
		map[string]any{"type": "InitialBindingCompleted", "status": "True"},
		map[string]any{"type": "BindingUpToDate", "status": "True"},
		map[string]any{"type": "Ready", "status": "True"},
		map[string]any{"type": "APIExportValid", "status": "True"},
	}
	return []map[string]any{
		{
			"apiVersion": "apis.kcp.io/v1alpha2",
			"kind":       "APIBinding",
			"metadata":   map[string]any{"name": "simpleclusters", "uid": "bind-sc-1"},
			"spec": map[string]any{
				"permissionClaims": []any{map[string]any{
					"group":        "openbao.apeiro.dev",
					"resource":     "openbaonamespaces",
					"identityHash": "ob-id-1",
					"verbs":        []any{"get", "list", "watch"},
					"state":        state,
					"selector":     map[string]any{"matchAll": true},
				}},
			},
			"status": map[string]any{
				"phase":      "Bound",
				"conditions": boundConds,
				"boundResources": []any{map[string]any{
					"group":    "showroom.apeirora.eu",
					"resource": "simpleclusters",
					"schema":   map[string]any{"identityHash": "sc-id-1"},
				}},
				"exportPermissionClaims": []any{map[string]any{
					"group":        "openbao.apeiro.dev",
					"resource":     "openbaonamespaces",
					"identityHash": "ob-id-1",
					"verbs":        []any{"get", "list", "watch"},
				}},
				"appliedPermissionClaims": applied,
			},
		},
		{
			"apiVersion": "apis.kcp.io/v1alpha2",
			"kind":       "APIBinding",
			"metadata":   map[string]any{"name": "openbao", "uid": "bind-ob-1"},
			"status": map[string]any{
				"phase":      "Bound",
				"conditions": boundConds,
				"boundResources": []any{map[string]any{
					"group":    "openbao.apeiro.dev",
					"resource": "openbaonamespaces",
					"schema":   map[string]any{"identityHash": "ob-id-1"},
				}},
			},
		},
	}
}

func openBaoNamespaceObj(name, parent, sub, resolvedPath, secretName string, appRole, ready, engineControl bool, labels map[string]any) map[string]any {
	auth := map[string]any{}
	if appRole {
		auth["appRole"] = map[string]any{
			"enabled": true,
			"secretRef": map[string]any{
				"name":      secretName,
				"namespace": "default",
			},
		}
	} else {
		auth["oidc"] = map[string]any{"enabled": true}
	}
	spec := map[string]any{
		"auth":                auth,
		"secretEngineControl": engineControl,
	}
	if parent != "" {
		spec["parentRef"] = map[string]any{"name": parent}
		spec["openBaoNamespace"] = sub
	}
	if engineControl {
		spec["secretEngines"] = []any{map[string]any{"path": "transit", "type": "transit"}}
	}
	phase := "Ready"
	if !ready {
		phase = "CreatingNamespace"
	}
	meta := map[string]any{"name": name}
	if labels != nil {
		meta["labels"] = labels
	}
	status := map[string]any{
		"phase": phase,
		"ready": ready,
		"resources": map[string]any{
			"openbaoNamespace": resolvedPath,
			"authMethodPath":   "approle",
		},
		"access": map[string]any{
			"namespace":      resolvedPath,
			"authMountPoint": "approle",
		},
	}
	if engineControl {
		status["secretEngines"] = []any{map[string]any{"path": "transit", "type": "transit", "ready": true}}
	}
	return map[string]any{
		"apiVersion": "openbao.apeiro.dev/v1",
		"kind":       "OpenBaoNamespace",
		"metadata":   meta,
		"spec":       spec,
		"status":     status,
	}
}

func operatorSecretObj(name, obnsName string) map[string]any {
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      name,
			"namespace": "default",
			"labels": map[string]any{
				openBaoOperatorManagedByLabel: openBaoOperatorName,
				openBaoOperatorInstanceLabel:  obnsName,
			},
		},
		"data": map[string]any{
			"role-id":   base64.StdEncoding.EncodeToString([]byte("role-123")),
			"secret-id": base64.StdEncoding.EncodeToString([]byte("secret-456")),
		},
	}
}

func testAccountModeSCPC() *showroomv1alpha1.SimpleClusterProviderConfig {
	return &showroomv1alpha1.SimpleClusterProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cloudferro", Namespace: "default"},
		Spec: showroomv1alpha1.SimpleClusterProviderConfigSpec{
			EncryptionProviders:  []showroomv1alpha1.EncryptionProviderType{showroomv1alpha1.EncryptionProviderOpenBao},
			OpenBaoNamespaceMode: showroomv1alpha1.OpenBaoNamespaceModeAccount,
		},
	}
}

func newTestDiscoveryReconciler(t *testing.T, sc *showroomv1alpha1.SimpleCluster) (*SimpleClusterReconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = showroomv1alpha1.AddToScheme(scheme)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(sc).WithObjects(sc).Build()
	return &SimpleClusterReconciler{
		Client:                    cl,
		Scheme:                    scheme,
		OpenBaoNamespaceDiscovery: true,
	}, cl
}

func TestResolveOpenBaoEncryption_Selection(t *testing.T) {
	ctx := context.Background()
	scpc := testAccountModeSCPC()

	t.Run("discovers child AppRole OpenBaoNamespace alongside OIDC root", func(t *testing.T) {
		sc := &showroomv1alpha1.SimpleCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "acct-team-a"},
			Spec: showroomv1alpha1.SimpleClusterSpec{
				Encryption: &showroomv1alpha1.EncryptionSpec{
					Provider: showroomv1alpha1.EncryptionProvider{Type: showroomv1alpha1.EncryptionProviderOpenBao},
				},
			},
		}
		r, cl := newTestDiscoveryReconciler(t, sc)
		kcp := &fakeAccountKCP{
			bindings: standardAccountBindings(true),
			openBaoNamespaces: []map[string]any{
				openBaoNamespaceObj("team-a", "", "", "kcp_orgs_showroom_team-a", "", false, true, false, nil),
				openBaoNamespaceObj("team-a-kms", "team-a", "kms", "kcp_orgs_showroom_team-a/sub_kms", "kms-approle", true, true, true, nil),
			},
			secrets: map[string]map[string]any{
				"default/kms-approle": operatorSecretObj("kms-approle", "team-a-kms"),
			},
		}
		res, err := r.resolveOpenBaoEncryption(ctx, sc, scpc, kcp.newTargetClient(t))
		if res != nil || err != nil {
			t.Fatalf("expected resolution to succeed, got res=%v err=%v", res, err)
		}
		var stored showroomv1alpha1.SimpleCluster
		if err := cl.Get(ctx, client.ObjectKeyFromObject(sc), &stored); err != nil {
			t.Fatal(err)
		}
		st := stored.Status.Encryption
		if st == nil || st.Namespace != "kcp_orgs_showroom_team-a/sub_kms" ||
			st.NamespaceSource != showroomv1alpha1.EncryptionNamespaceDiscovered ||
			st.OpenBaoNamespaceRef != "team-a-kms" ||
			st.TransitMount != "transit" ||
			st.ApproleMount != "approle" ||
			st.CredentialsSecretName != "kms-approle" {
			t.Fatalf("unexpected resolved encryption status: %+v", st)
		}
	})

	t.Run("explicit override takes precedence over default discovery", func(t *testing.T) {
		sc := &showroomv1alpha1.SimpleCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "demo-ovr", Namespace: "acct-team-a"},
			Spec: showroomv1alpha1.SimpleClusterSpec{
				Encryption: &showroomv1alpha1.EncryptionSpec{
					Provider: showroomv1alpha1.EncryptionProvider{
						Type:      showroomv1alpha1.EncryptionProviderOpenBao,
						Namespace: "kms-custom",
					},
				},
			},
		}
		r, _ := newTestDiscoveryReconciler(t, sc)
		kcp := &fakeAccountKCP{
			bindings: standardAccountBindings(true),
			openBaoNamespaces: []map[string]any{
				openBaoNamespaceObj("team-a", "", "", "kcp_orgs_showroom_team-a", "", false, true, false, nil),
				openBaoNamespaceObj("kms-default", "team-a", "default", "kcp_orgs_showroom_team-a/sub_default", "def-sec", true, true, true, map[string]any{LabelOpenBaoKMSDefault: "true"}),
				openBaoNamespaceObj("kms-custom", "team-a", "custom", "kcp_orgs_showroom_team-a/sub_custom", "cust-sec", true, true, true, nil),
			},
			secrets: map[string]map[string]any{
				"default/def-sec":  operatorSecretObj("def-sec", "kms-default"),
				"default/cust-sec": operatorSecretObj("cust-sec", "kms-custom"),
			},
		}
		res, err := r.resolveOpenBaoEncryption(ctx, sc, scpc, kcp.newTargetClient(t))
		if res != nil || err != nil {
			t.Fatalf("expected override resolution to succeed, got res=%v err=%v", res, err)
		}
		if sc.Status.Encryption == nil || sc.Status.Encryption.Namespace != "kcp_orgs_showroom_team-a/sub_custom" ||
			sc.Status.Encryption.NamespaceSource != showroomv1alpha1.EncryptionNamespaceOverride ||
			sc.Status.Encryption.CredentialsSecretName != "cust-sec" {
			t.Fatalf("override did not take precedence: %+v", sc.Status.Encryption)
		}
	})

	t.Run("cross-account override fails closed without falling back", func(t *testing.T) {
		sc := &showroomv1alpha1.SimpleCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "demo-xacct", Namespace: "acct-team-a"},
			Spec: showroomv1alpha1.SimpleClusterSpec{
				Encryption: &showroomv1alpha1.EncryptionSpec{
					Provider: showroomv1alpha1.EncryptionProvider{
						Type:      showroomv1alpha1.EncryptionProviderOpenBao,
						Namespace: "kcp_orgs_showroom_team-b/sub_kms",
					},
				},
			},
		}
		r, _ := newTestDiscoveryReconciler(t, sc)
		kcp := &fakeAccountKCP{
			bindings: standardAccountBindings(true),
			openBaoNamespaces: []map[string]any{
				openBaoNamespaceObj("team-a-kms", "", "", "kcp_orgs_showroom_team-a", "kms-approle", true, true, true, nil),
			},
			secrets: map[string]map[string]any{
				"default/kms-approle": operatorSecretObj("kms-approle", "team-a-kms"),
			},
		}
		res, err := r.resolveOpenBaoEncryption(ctx, sc, scpc, kcp.newTargetClient(t))
		if res == nil || err != nil {
			t.Fatalf("expected fail-closed result without error, got res=%v err=%v", res, err)
		}
		if sc.Status.Encryption != nil {
			t.Fatalf("must not record fallback namespace on failure: %+v", sc.Status.Encryption)
		}
		cond := apimeta.FindStatusCondition(sc.Status.Conditions, showroomv1alpha1.ConditionEncryptionReady)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "OpenBaoAccessDenied" {
			t.Fatalf("expected OpenBaoAccessDenied condition, got %+v", cond)
		}
	})
}

func TestResolveOpenBaoEncryption_Prerequisites(t *testing.T) {
	ctx := context.Background()
	scpc := testAccountModeSCPC()

	t.Run("unaccepted OpenBao permission claim fails closed", func(t *testing.T) {
		sc := &showroomv1alpha1.SimpleCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "demo-nobind", Namespace: "acct-team-a"},
			Spec: showroomv1alpha1.SimpleClusterSpec{
				Encryption: &showroomv1alpha1.EncryptionSpec{
					Provider: showroomv1alpha1.EncryptionProvider{Type: showroomv1alpha1.EncryptionProviderOpenBao},
				},
			},
		}
		r, _ := newTestDiscoveryReconciler(t, sc)
		kcp := &fakeAccountKCP{bindings: standardAccountBindings(false)}
		res, err := r.resolveOpenBaoEncryption(ctx, sc, scpc, kcp.newTargetClient(t))
		if res == nil || err != nil {
			t.Fatalf("expected fail-closed result, got res=%v err=%v", res, err)
		}
		cond := apimeta.FindStatusCondition(sc.Status.Conditions, showroomv1alpha1.ConditionEncryptionReady)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "OpenBaoNamespaceUnavailable" {
			t.Fatalf("expected OpenBaoNamespaceUnavailable, got %+v", cond)
		}
	})

	t.Run("unready OpenBaoNamespace parks and requeues without creating children", func(t *testing.T) {
		sc := &showroomv1alpha1.SimpleCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "demo-notready", Namespace: "acct-team-a"},
			Spec: showroomv1alpha1.SimpleClusterSpec{
				Encryption: &showroomv1alpha1.EncryptionSpec{
					Provider: showroomv1alpha1.EncryptionProvider{Type: showroomv1alpha1.EncryptionProviderOpenBao},
				},
			},
		}
		r, _ := newTestDiscoveryReconciler(t, sc)
		kcp := &fakeAccountKCP{
			bindings: standardAccountBindings(true),
			openBaoNamespaces: []map[string]any{
				openBaoNamespaceObj("team-a-kms", "", "", "kcp_orgs_showroom_team-a", "kms-approle", true, false, true, nil),
			},
		}
		res, err := r.resolveOpenBaoEncryption(ctx, sc, scpc, kcp.newTargetClient(t))
		if res == nil || res.RequeueAfter == 0 || err != nil {
			t.Fatalf("expected requeue result, got res=%v err=%v", res, err)
		}
		cond := apimeta.FindStatusCondition(sc.Status.Conditions, showroomv1alpha1.ConditionEncryptionReady)
		if cond == nil || cond.Reason != "OpenBaoNamespaceNotReady" {
			t.Fatalf("expected OpenBaoNamespaceNotReady, got %+v", cond)
		}
	})

	t.Run("ambiguous AppRole namespaces fail closed with guidance", func(t *testing.T) {
		sc := &showroomv1alpha1.SimpleCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "demo-ambig", Namespace: "acct-team-a"},
			Spec: showroomv1alpha1.SimpleClusterSpec{
				Encryption: &showroomv1alpha1.EncryptionSpec{
					Provider: showroomv1alpha1.EncryptionProvider{Type: showroomv1alpha1.EncryptionProviderOpenBao},
				},
			},
		}
		r, _ := newTestDiscoveryReconciler(t, sc)
		kcp := &fakeAccountKCP{
			bindings: standardAccountBindings(true),
			openBaoNamespaces: []map[string]any{
				openBaoNamespaceObj("kms-1", "", "", "kcp_orgs_showroom_team-a", "sec-1", true, true, true, nil),
				openBaoNamespaceObj("kms-2", "", "", "kcp_orgs_showroom_team-a", "sec-2", true, true, true, nil),
			},
		}
		res, err := r.resolveOpenBaoEncryption(ctx, sc, scpc, kcp.newTargetClient(t))
		if res == nil || err != nil {
			t.Fatalf("expected fail-closed result, got res=%v err=%v", res, err)
		}
		cond := apimeta.FindStatusCondition(sc.Status.Conditions, showroomv1alpha1.ConditionEncryptionReady)
		if cond == nil || cond.Reason != "OpenBaoNamespaceAmbiguous" {
			t.Fatalf("expected OpenBaoNamespaceAmbiguous, got %+v", cond)
		}
	})

	t.Run("unowned Secret is rejected with bounded retry", func(t *testing.T) {
		sc := &showroomv1alpha1.SimpleCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "demo-badsec", Namespace: "acct-team-a"},
			Spec: showroomv1alpha1.SimpleClusterSpec{
				Encryption: &showroomv1alpha1.EncryptionSpec{
					Provider: showroomv1alpha1.EncryptionProvider{Type: showroomv1alpha1.EncryptionProviderOpenBao},
				},
			},
		}
		r, _ := newTestDiscoveryReconciler(t, sc)
		wrongSecret := operatorSecretObj("kms-approle", "some-other-obns")
		kcp := &fakeAccountKCP{
			bindings: standardAccountBindings(true),
			openBaoNamespaces: []map[string]any{
				openBaoNamespaceObj("team-a-kms", "", "", "kcp_orgs_showroom_team-a", "kms-approle", true, true, true, nil),
			},
			secrets: map[string]map[string]any{"default/kms-approle": wrongSecret},
		}
		res, err := r.resolveOpenBaoEncryption(ctx, sc, scpc, kcp.newTargetClient(t))
		if res == nil || err != nil {
			t.Fatalf("expected fail-closed result, got res=%v err=%v", res, err)
		}
		if res.RequeueAfter <= 0 {
			t.Fatalf("expected bounded RequeueAfter for repairable prerequisite failure, got %+v", res)
		}
		cond := apimeta.FindStatusCondition(sc.Status.Conditions, showroomv1alpha1.ConditionEncryptionReady)
		if cond == nil || cond.Reason != "OpenBaoCredentialsUnavailable" {
			t.Fatalf("expected OpenBaoCredentialsUnavailable, got %+v", cond)
		}
	})

	t.Run("missing OpenBaoNamespace returns bounded retry", func(t *testing.T) {
		sc := &showroomv1alpha1.SimpleCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "demo-empty", Namespace: "acct-team-a"},
			Spec: showroomv1alpha1.SimpleClusterSpec{
				Encryption: &showroomv1alpha1.EncryptionSpec{
					Provider: showroomv1alpha1.EncryptionProvider{Type: showroomv1alpha1.EncryptionProviderOpenBao},
				},
			},
		}
		r, _ := newTestDiscoveryReconciler(t, sc)
		kcp := &fakeAccountKCP{bindings: standardAccountBindings(true)}
		res, err := r.resolveOpenBaoEncryption(ctx, sc, scpc, kcp.newTargetClient(t))
		if res == nil || err != nil {
			t.Fatalf("expected fail-closed result, got res=%v err=%v", res, err)
		}
		if res.RequeueAfter <= 0 {
			t.Fatalf("expected bounded RequeueAfter when account prerequisites are missing, got %+v", res)
		}
		cond := apimeta.FindStatusCondition(sc.Status.Conditions, showroomv1alpha1.ConditionEncryptionReady)
		if cond == nil || cond.Reason != "OpenBaoNamespaceUnavailable" {
			t.Fatalf("expected OpenBaoNamespaceUnavailable, got %+v", cond)
		}
	})
}

func TestResolveOpenBaoEncryption_ModeFlips(t *testing.T) {
	ctx := context.Background()
	scpc := testAccountModeSCPC()

	t.Run("Account to Platform SCPC flip preserves locked account namespace", func(t *testing.T) {
		locked := &showroomv1alpha1.SimpleClusterEncryptionStatus{
			Provider:              showroomv1alpha1.EncryptionProviderOpenBao,
			Namespace:             "kcp_orgs_showroom_team-a/sub_kms",
			NamespaceSource:       showroomv1alpha1.EncryptionNamespaceDiscovered,
			OpenBaoNamespaceRef:   "team-a-kms",
			TransitMount:          "transit",
			ApproleMount:          "approle",
			CredentialsSecretName: "kms-approle",
		}
		sc := &showroomv1alpha1.SimpleCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "demo-locked", Namespace: "acct-team-a"},
			Spec: showroomv1alpha1.SimpleClusterSpec{
				Encryption: &showroomv1alpha1.EncryptionSpec{
					Provider: showroomv1alpha1.EncryptionProvider{Type: showroomv1alpha1.EncryptionProviderOpenBao},
				},
			},
			Status: showroomv1alpha1.SimpleClusterStatus{Encryption: locked.DeepCopy()},
		}
		platformSCPC := &showroomv1alpha1.SimpleClusterProviderConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "cloudferro"},
			Spec: showroomv1alpha1.SimpleClusterProviderConfigSpec{
				OpenBaoNamespaceMode: showroomv1alpha1.OpenBaoNamespaceModePlatform,
			},
		}
		r, cl := newTestDiscoveryReconciler(t, sc)
		kcp := &fakeAccountKCP{}
		res, err := r.resolveOpenBaoEncryption(ctx, sc, platformSCPC, kcp.newTargetClient(t))
		if res != nil || err != nil {
			t.Fatalf("expected locked cluster to proceed without overwrite, got res=%v err=%v", res, err)
		}
		var stored showroomv1alpha1.SimpleCluster
		if err := cl.Get(ctx, client.ObjectKeyFromObject(sc), &stored); err != nil {
			t.Fatal(err)
		}
		if stored.Status.Encryption == nil || *stored.Status.Encryption != *locked {
			t.Fatalf("locked account encryption was overwritten: got %+v, want %+v", stored.Status.Encryption, locked)
		}
	})

	t.Run("Platform to Account SCPC flip preserves existing platform child", func(t *testing.T) {
		sc := &showroomv1alpha1.SimpleCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "demo-existing-platform", Namespace: "acct-team-a"},
			Spec: showroomv1alpha1.SimpleClusterSpec{
				Encryption: &showroomv1alpha1.EncryptionSpec{
					Provider: showroomv1alpha1.EncryptionProvider{Type: showroomv1alpha1.EncryptionProviderOpenBao},
				},
			},
			Status: showroomv1alpha1.SimpleClusterStatus{
				AccountResources: []showroomv1alpha1.AccountResourceStatus{
					{ResourceName: "cluster", APIVersion: "ubuntu.apeirora.eu/v1alpha1", Kind: "UbuntuCluster", Name: "demo-existing-platform", Namespace: "default"},
				},
			},
		}
		r, cl := newTestDiscoveryReconciler(t, sc)
		kcp := &fakeAccountKCP{
			bindings: standardAccountBindings(true),
			openBaoNamespaces: []map[string]any{
				openBaoNamespaceObj("team-a-kms", "", "", "kcp_orgs_showroom_team-a", "kms-approle", true, true, true, nil),
			},
			secrets: map[string]map[string]any{"default/kms-approle": operatorSecretObj("kms-approle", "team-a-kms")},
		}
		res, err := r.resolveOpenBaoEncryption(ctx, sc, scpc, kcp.newTargetClient(t))
		if res != nil || err != nil {
			t.Fatalf("expected existing platform child to stay in platform mode, got res=%v err=%v", res, err)
		}
		var stored showroomv1alpha1.SimpleCluster
		if err := cl.Get(ctx, client.ObjectKeyFromObject(sc), &stored); err != nil {
			t.Fatal(err)
		}
		if stored.Status.Encryption == nil ||
			stored.Status.Encryption.NamespaceSource != showroomv1alpha1.EncryptionNamespacePlatformDefault ||
			stored.Status.Encryption.Namespace != "" ||
			stored.Status.Encryption.OpenBaoNamespaceRef != "" {
			t.Fatalf("existing platform child must not claim account namespace, got %+v", stored.Status.Encryption)
		}
	})
}

func TestEncryptionNamespaceAttestationMismatch(t *testing.T) {
	sc := &showroomv1alpha1.SimpleCluster{
		Spec: showroomv1alpha1.SimpleClusterSpec{
			Encryption: &showroomv1alpha1.EncryptionSpec{
				Provider: showroomv1alpha1.EncryptionProvider{Type: showroomv1alpha1.EncryptionProviderOpenBao},
			},
		},
		Status: showroomv1alpha1.SimpleClusterStatus{
			Phase: showroomv1alpha1.PhaseProvisioning,
			Encryption: &showroomv1alpha1.SimpleClusterEncryptionStatus{
				Provider:            showroomv1alpha1.EncryptionProviderOpenBao,
				Namespace:           "kcp_orgs_showroom_team-a/sub_kms",
				NamespaceSource:     showroomv1alpha1.EncryptionNamespaceDiscovered,
				OpenBaoNamespaceRef: "kms",
			},
		},
	}
	scpc := &showroomv1alpha1.SimpleClusterProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cloudferro"},
		Spec: showroomv1alpha1.SimpleClusterProviderConfigSpec{
			KubeconfigSource:    showroomv1alpha1.KubeconfigSource{ResourceName: "cluster"},
			EncryptionProviders: []showroomv1alpha1.EncryptionProviderType{showroomv1alpha1.EncryptionProviderOpenBao},
		},
	}
	wrongChild := &unstructured.Unstructured{
		Object: map[string]any{
			"status": map[string]any{
				"encryption": map[string]any{"namespace": "simple-cluster"},
				"conditions": []any{
					map[string]any{"type": showroomv1alpha1.ConditionEncryptionReady, "status": "True", "reason": "Encrypted"},
				},
			},
		},
	}
	expected := expectedEncryptionNamespace(sc)
	observed := childEncryptionNamespace(wrongChild)
	if expected != "kcp_orgs_showroom_team-a/sub_kms" || observed != "simple-cluster" || expected == observed {
		t.Fatalf("expected namespace mismatch, got expected=%q observed=%q", expected, observed)
	}
	setEncryptionCondition(sc, scpc, true, false)
	setEncryptionNamespaceMismatch(sc, "cluster", expected, observed)
	cond := apimeta.FindStatusCondition(sc.Status.Conditions, showroomv1alpha1.ConditionEncryptionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "EncryptionNamespaceMismatch" {
		t.Fatalf("expected EncryptionNamespaceMismatch, got %+v", cond)
	}
}

func TestPropagateChildEncryptionFailure(t *testing.T) {
	sc := &showroomv1alpha1.SimpleCluster{
		Spec: showroomv1alpha1.SimpleClusterSpec{
			Encryption: &showroomv1alpha1.EncryptionSpec{
				Provider: showroomv1alpha1.EncryptionProvider{Type: showroomv1alpha1.EncryptionProviderOpenBao},
			},
		},
	}
	child := &unstructured.Unstructured{
		Object: map[string]any{
			"status": map[string]any{
				"conditions": []any{
					map[string]any{
						"type":    showroomv1alpha1.ConditionEncryptionReady,
						"status":  "False",
						"reason":  "OpenBaoAccessDenied",
						"message": "openbao auth/approle/login: HTTP 400: invalid role or secret ID",
					},
				},
			},
		},
	}
	propagateChildEncryptionFailure(sc, child)
	cond := apimeta.FindStatusCondition(sc.Status.Conditions, showroomv1alpha1.ConditionEncryptionReady)
	if cond == nil || cond.Reason != "OpenBaoAccessDenied" || !strings.Contains(cond.Message, "invalid role or secret ID") {
		t.Fatalf("child encryption failure not propagated: %+v", cond)
	}
}

var _ = schema.GroupVersionKind{}

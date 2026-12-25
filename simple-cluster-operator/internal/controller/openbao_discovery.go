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
	"fmt"
	"sort"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	showroomv1alpha1 "github.com/apeirora/showroom-msp-simple-cluster/simple-cluster-operator/api/v1alpha1"
	"github.com/apeirora/showroom-msp-simple-cluster/simple-cluster-operator/internal/target"
)

const (
	// LabelOpenBaoKMSDefault disambiguates automatic discovery when an account
	// workspace contains more than one AppRole-enabled OpenBaoNamespace.
	LabelOpenBaoKMSDefault = "showroom.apeirora.eu/simplecluster-kms-default"

	openBaoOperatorManagedByLabel       = "app.kubernetes.io/managed-by"
	openBaoOperatorInstanceLabel        = "app.kubernetes.io/instance"
	openBaoOperatorName                 = "openbao-operator"
	openBaoNamespacePrefixKCP           = "kcp_"
	openBaoNamespacePrefixSub           = "sub_"
	defaultOpenBaoApproleMount          = "approle"
	openBaoTransitEngineType            = "transit"
	reasonOpenBaoAccessDenied           = "OpenBaoAccessDenied"
	reasonOpenBaoNamespaceUnavailable   = "OpenBaoNamespaceUnavailable"
	reasonOpenBaoCredentialsUnavailable = "OpenBaoCredentialsUnavailable"
)

var (
	openBaoNamespaceGVK = schema.GroupVersionKind{
		Group:   "openbao.apeiro.dev",
		Version: "v1",
		Kind:    "OpenBaoNamespace",
	}
	coreSecretsGVR = schema.GroupVersionResource{
		Group:    "",
		Version:  "v1",
		Resource: "secrets",
	}
)

type discoveredOpenBaoNamespace struct {
	Name                string
	Labels              map[string]string
	ParentName          string
	SubName             string
	ResolvedPath        string
	Phase               string
	Ready               bool
	AppRoleEnabled      bool
	AppRoleSecretName   string
	AppRoleSecretNS     string
	AuthMountPoint      string
	SecretEngineControl bool
	SpecTransitMounts   []string
	ReadyTransitMounts  []string
}

func (r *SimpleClusterReconciler) usesAccountOpenBaoDiscovery(scpc *showroomv1alpha1.SimpleClusterProviderConfig) bool {
	switch scpc.Spec.OpenBaoNamespaceMode {
	case showroomv1alpha1.OpenBaoNamespaceModeAccount:
		return true
	case showroomv1alpha1.OpenBaoNamespaceModePlatform:
		return false
	default:
		return r.OpenBaoNamespaceDiscovery
	}
}

// resolveOpenBaoEncryption resolves the OpenBao namespace and credentials for
// an encrypted SimpleCluster BEFORE any child resource is created.
// A non-nil Result means the reconcile must stop here (status was updated).
func (r *SimpleClusterReconciler) resolveOpenBaoEncryption(
	ctx context.Context,
	sc *showroomv1alpha1.SimpleCluster,
	scpc *showroomv1alpha1.SimpleClusterProviderConfig,
	tc *target.Client,
) (*ctrl.Result, error) {
	if !sc.Spec.EncryptionEnabled() || sc.Spec.Encryption.Provider.Type != showroomv1alpha1.EncryptionProviderOpenBao {
		return nil, nil
	}

	// Once locked to an account OpenBaoNamespace before child creation, keep the
	// recorded account resolution stable even if the SCPC switches back to
	// Platform mode or another OpenBaoNamespace is added later.
	if st := sc.Status.Encryption; st != nil && st.Namespace != "" && st.OpenBaoNamespaceRef != "" {
		return nil, nil
	}

	// Platform mode (explicit SCPC opt-out or discovery flag off), or an already
	// provisioned child without an account lock (existing platform-encrypted
	// cluster when the SCPC later switches to Account mode): record/preserve
	// platform placement without claiming an account namespace for existing keys.
	if !r.usesAccountOpenBaoDiscovery(scpc) || len(sc.Status.AccountResources) > 0 || len(sc.Status.Resources) > 0 {
		return r.recordPlatformOpenBaoEncryption(ctx, sc)
	}

	auth, err := target.ResolveAccountResource(ctx, tc.Dynamic, tc.Mapper, tc.ProviderIdentity, openBaoNamespaceGVK, "get", "list")
	if err != nil {
		res, ferr := r.failOpenBaoEncryption(ctx, sc, reasonOpenBaoNamespaceUnavailable,
			fmt.Sprintf("cannot access account OpenBaoNamespace resources (ensure openbao.apeiro.dev is bound and its permission claim is accepted): %v", err), false)
		return &res, ferr
	}

	parsed, byName, reason, msg := listAccountOpenBaoNamespaces(ctx, tc, auth)
	if reason != "" {
		res, ferr := r.failOpenBaoEncryption(ctx, sc, reason, msg, false)
		return &res, ferr
	}

	override := strings.TrimSpace(sc.Spec.Encryption.Provider.Namespace)
	selected, source, reason, msg := selectOpenBaoNamespace(override, parsed)
	if reason != "" {
		res, ferr := r.failOpenBaoEncryption(ctx, sc, reason, msg, false)
		return &res, ferr
	}

	transitMount, reason, msg, requeue := validateSelectedOpenBaoNamespace(ctx, tc, *selected, byName)
	if reason != "" {
		res, ferr := r.failOpenBaoEncryption(ctx, sc, reason, msg, requeue)
		return &res, ferr
	}

	approleMount := normalizeMountPath(selected.AuthMountPoint)
	if approleMount == "" {
		approleMount = defaultOpenBaoApproleMount
	}

	resolved := &showroomv1alpha1.SimpleClusterEncryptionStatus{
		Provider:              showroomv1alpha1.EncryptionProviderOpenBao,
		Namespace:             selected.ResolvedPath,
		NamespaceSource:       source,
		OpenBaoNamespaceRef:   selected.Name,
		TransitMount:          transitMount,
		ApproleMount:          approleMount,
		CredentialsSecretName: selected.AppRoleSecretName,
	}

	patch := client.MergeFrom(sc.DeepCopy())
	sc.Status.Encryption = resolved
	if err := r.Status().Patch(ctx, sc, patch); err != nil {
		return &ctrl.Result{}, err
	}
	return nil, nil
}

func (r *SimpleClusterReconciler) recordPlatformOpenBaoEncryption(
	ctx context.Context,
	sc *showroomv1alpha1.SimpleCluster,
) (*ctrl.Result, error) {
	desired := &showroomv1alpha1.SimpleClusterEncryptionStatus{
		Provider:        showroomv1alpha1.EncryptionProviderOpenBao,
		Namespace:       sc.Spec.Encryption.Provider.Namespace,
		NamespaceSource: showroomv1alpha1.EncryptionNamespacePlatformDefault,
	}
	if desired.Namespace != "" {
		desired.NamespaceSource = showroomv1alpha1.EncryptionNamespaceOverride
	}
	if sc.Status.Encryption == nil || *sc.Status.Encryption != *desired {
		patch := client.MergeFrom(sc.DeepCopy())
		sc.Status.Encryption = desired
		if err := r.Status().Patch(ctx, sc, patch); err != nil {
			return &ctrl.Result{}, err
		}
	}
	return nil, nil
}

func listAccountOpenBaoNamespaces(
	ctx context.Context,
	tc *target.Client,
	auth *target.AccountAuthorization,
) ([]discoveredOpenBaoNamespace, map[string]discoveredOpenBaoNamespace, string, string) {
	list, err := tc.Dynamic.Resource(auth.Mapping.Resource).List(ctx, metav1.ListOptions{})
	if err != nil {
		reason := reasonOpenBaoNamespaceUnavailable
		if apierrors.IsForbidden(err) {
			reason = reasonOpenBaoAccessDenied
		}
		return nil, nil, reason, fmt.Sprintf("list account OpenBaoNamespace resources: %v", err)
	}
	parsed := make([]discoveredOpenBaoNamespace, 0, len(list.Items))
	byName := make(map[string]discoveredOpenBaoNamespace, len(list.Items))
	for i := range list.Items {
		item := &list.Items[i]
		if err := auth.CheckObject(item); err != nil {
			continue
		}
		p := parseOpenBaoNamespace(item)
		parsed = append(parsed, p)
		byName[p.Name] = p
	}
	sort.Slice(parsed, func(i, j int) bool { return parsed[i].Name < parsed[j].Name })
	return parsed, byName, "", ""
}

func selectOpenBaoNamespace(
	override string,
	parsed []discoveredOpenBaoNamespace,
) (*discoveredOpenBaoNamespace, showroomv1alpha1.EncryptionNamespaceSource, string, string) {
	if override != "" {
		for i := range parsed {
			if parsed[i].Name == override || (parsed[i].ResolvedPath != "" && parsed[i].ResolvedPath == override) {
				return &parsed[i], showroomv1alpha1.EncryptionNamespaceOverride, "", ""
			}
		}
		return nil, "", reasonOpenBaoAccessDenied,
			fmt.Sprintf("requested OpenBao namespace %q was not found in this account workspace; overrides cannot reference namespaces outside the account", override)
	}
	if len(parsed) == 0 {
		return nil, "", reasonOpenBaoNamespaceUnavailable,
			"no OpenBaoNamespace resource was found in this account workspace; provision an AppRole-enabled OpenBaoNamespace or set spec.encryption.provider.namespace"
	}
	var candidates []discoveredOpenBaoNamespace
	for _, p := range parsed {
		if p.AppRoleEnabled {
			candidates = append(candidates, p)
		}
	}
	switch len(candidates) {
	case 0:
		names := make([]string, 0, len(parsed))
		for _, p := range parsed {
			names = append(names, p.Name)
		}
		return nil, "", "OpenBaoNamespaceAuthUnsupported",
			fmt.Sprintf("account OpenBaoNamespace(s) [%s] do not enable AppRole authentication required for SimpleCluster KMS", strings.Join(names, ", "))
	case 1:
		c := candidates[0]
		return &c, showroomv1alpha1.EncryptionNamespaceDiscovered, "", ""
	default:
		var defaults []discoveredOpenBaoNamespace
		for _, c := range candidates {
			if c.Labels[LabelOpenBaoKMSDefault] == strconv.FormatBool(true) {
				defaults = append(defaults, c)
			}
		}
		if len(defaults) == 1 {
			c := defaults[0]
			return &c, showroomv1alpha1.EncryptionNamespaceDiscovered, "", ""
		}
		names := make([]string, 0, len(candidates))
		for _, c := range candidates {
			names = append(names, c.Name)
		}
		return nil, "", "OpenBaoNamespaceAmbiguous",
			fmt.Sprintf("multiple AppRole-enabled OpenBaoNamespaces found in this account [%s]; set spec.encryption.provider.namespace or label one with %s=true",
				strings.Join(names, ", "), LabelOpenBaoKMSDefault)
	}
}

func validateSelectedOpenBaoNamespace(
	ctx context.Context,
	tc *target.Client,
	selected discoveredOpenBaoNamespace,
	byName map[string]discoveredOpenBaoNamespace,
) (string, string, string, bool) {
	if !selected.AppRoleEnabled {
		return "", "OpenBaoNamespaceAuthUnsupported",
			fmt.Sprintf("OpenBaoNamespace %q does not enable AppRole authentication required for SimpleCluster KMS", selected.Name), false
	}
	if !selected.Ready || selected.Phase != "Ready" {
		return "", "OpenBaoNamespaceNotReady",
			fmt.Sprintf("waiting for OpenBaoNamespace %q to become Ready (phase=%q, ready=%t)", selected.Name, selected.Phase, selected.Ready), true
	}
	if err := validateOpenBaoNamespacePath(selected, byName); err != nil {
		return "", reasonOpenBaoAccessDenied,
			fmt.Sprintf("OpenBaoNamespace %q failed account path validation: %v", selected.Name, err), false
	}
	transitMount, err := resolveOpenBaoTransitMount(selected)
	if err != nil {
		return "", "OpenBaoTransitUnavailable", err.Error(), false
	}
	if selected.AppRoleSecretName == "" {
		return "", reasonOpenBaoCredentialsUnavailable,
			fmt.Sprintf("OpenBaoNamespace %q has no spec.auth.appRole.secretRef.name", selected.Name), false
	}
	if selected.AppRoleSecretNS != tc.AccountParent.Namespace {
		return "", reasonOpenBaoCredentialsUnavailable,
			fmt.Sprintf("OpenBaoNamespace %q stores its AppRole Secret in namespace %q, which differs from SimpleCluster namespace %q",
				selected.Name, selected.AppRoleSecretNS, tc.AccountParent.Namespace), false
	}
	if err := verifyAccountOpenBaoSecret(ctx, tc, selected.Name, tc.AccountParent.Namespace, selected.AppRoleSecretName); err != nil {
		reason := reasonOpenBaoCredentialsUnavailable
		if apierrors.IsForbidden(err) {
			reason = reasonOpenBaoAccessDenied
		}
		return "", reason, err.Error(), apierrors.IsNotFound(err)
	}
	return transitMount, "", "", false
}

func parseOpenBaoNamespace(obj *unstructured.Unstructured) discoveredOpenBaoNamespace {
	out := discoveredOpenBaoNamespace{
		Name:   obj.GetName(),
		Labels: obj.GetLabels(),
	}
	out.ParentName, _, _ = unstructured.NestedString(obj.Object, "spec", "parentRef", "name")
	out.SubName, _, _ = unstructured.NestedString(obj.Object, "spec", "openBaoNamespace")
	out.SecretEngineControl, _, _ = unstructured.NestedBool(obj.Object, "spec", "secretEngineControl")
	out.Phase, _, _ = unstructured.NestedString(obj.Object, "status", "phase")
	out.Ready, _, _ = unstructured.NestedBool(obj.Object, "status", "ready")
	out.ResolvedPath, _, _ = unstructured.NestedString(obj.Object, "status", "resources", "openbaoNamespace")
	if out.ResolvedPath == "" {
		out.ResolvedPath, _, _ = unstructured.NestedString(obj.Object, "status", "access", "namespace")
	}
	out.AuthMountPoint, _, _ = unstructured.NestedString(obj.Object, "status", "access", "authMountPoint")
	if out.AuthMountPoint == "" {
		out.AuthMountPoint, _, _ = unstructured.NestedString(obj.Object, "status", "resources", "authMethodPath")
	}

	if appRoleMap, ok, _ := unstructured.NestedMap(obj.Object, "spec", "auth", "appRole"); ok && appRoleMap != nil {
		enabled, hasEnabled, _ := unstructured.NestedBool(appRoleMap, "enabled")
		// CRD defaults spec.auth.appRole.enabled to true when omitted.
		out.AppRoleEnabled = !hasEnabled || enabled
		out.AppRoleSecretName, _, _ = unstructured.NestedString(appRoleMap, "secretRef", "name")
		out.AppRoleSecretNS, _, _ = unstructured.NestedString(appRoleMap, "secretRef", "namespace")
	}

	if engines, ok, _ := unstructured.NestedSlice(obj.Object, "spec", "secretEngines"); ok {
		for _, e := range engines {
			m, ok := e.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			p, _ := m["path"].(string)
			if typ == openBaoTransitEngineType && p != "" {
				out.SpecTransitMounts = append(out.SpecTransitMounts, normalizeMountPath(p))
			}
		}
	}
	if engines, ok, _ := unstructured.NestedSlice(obj.Object, "status", "secretEngines"); ok {
		for _, e := range engines {
			m, ok := e.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			p, _ := m["path"].(string)
			ready, _ := m["ready"].(bool)
			if typ == openBaoTransitEngineType && p != "" && ready {
				out.ReadyTransitMounts = append(out.ReadyTransitMounts, normalizeMountPath(p))
			}
		}
	}
	return out
}

// validateOpenBaoNamespacePath checks that the resolved OpenBao namespace path
// stays within the KCP tenant prefix (kcp_) and matches the spec.parentRef chain
// inside the same account workspace, preventing forged status paths from
// targeting platform or foreign namespaces.
func validateOpenBaoNamespacePath(ns discoveredOpenBaoNamespace, byName map[string]discoveredOpenBaoNamespace) error {
	p := strings.TrimSpace(ns.ResolvedPath)
	if p == "" {
		return fmt.Errorf("status.resources.openbaoNamespace is empty")
	}
	if strings.Contains(p, "..") || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.ContainsAny(p, " \t\n\"'\\") {
		return fmt.Errorf("resolved path %q is malformed", p)
	}
	if !strings.HasPrefix(p, openBaoNamespacePrefixKCP) {
		return fmt.Errorf("resolved path %q does not use the KCP tenant namespace prefix %q", p, openBaoNamespacePrefixKCP)
	}

	visited := map[string]bool{ns.Name: true}
	cur := ns
	for cur.ParentName != "" {
		if visited[cur.ParentName] {
			return fmt.Errorf("cyclic parentRef chain through %q", cur.ParentName)
		}
		visited[cur.ParentName] = true
		parent, ok := byName[cur.ParentName]
		if !ok {
			return fmt.Errorf("parent OpenBaoNamespace %q not found in this account workspace", cur.ParentName)
		}
		if cur.SubName == "" {
			return fmt.Errorf("child OpenBaoNamespace %q has empty spec.openBaoNamespace", cur.Name)
		}
		expected := parent.ResolvedPath + "/" + openBaoNamespacePrefixSub + cur.SubName
		if cur.ResolvedPath != expected {
			return fmt.Errorf("child path %q does not match parent path %q + /%s%s",
				cur.ResolvedPath, parent.ResolvedPath, openBaoNamespacePrefixSub, cur.SubName)
		}
		cur = parent
	}
	return nil
}

func resolveOpenBaoTransitMount(ns discoveredOpenBaoNamespace) (string, error) {
	pick := func(candidates []string) string {
		if len(candidates) == 0 {
			return ""
		}
		for _, preferred := range []string{"simplecluster-kms", openBaoTransitEngineType} {
			for _, c := range candidates {
				if c == preferred {
					return c
				}
			}
		}
		sorted := append([]string(nil), candidates...)
		sort.Strings(sorted)
		return sorted[0]
	}

	if ns.SecretEngineControl {
		// When the OpenBao operator controls secret engines declaratively, any
		// mount omitted from spec.secretEngines is unmounted on reconcile.
		declared := make(map[string]bool, len(ns.SpecTransitMounts))
		for _, m := range ns.SpecTransitMounts {
			declared[m] = true
		}
		var usable []string
		for _, m := range ns.ReadyTransitMounts {
			if declared[m] {
				usable = append(usable, m)
			}
		}
		if m := pick(usable); m != "" {
			return m, nil
		}
		return "", fmt.Errorf("OpenBaoNamespace %q has secretEngineControl=true but no ready transit engine declared in spec.secretEngines", ns.Name)
	}

	if m := pick(ns.ReadyTransitMounts); m != "" {
		return m, nil
	}
	// secretEngineControl=false: use the ubuntu operator's configured Transit mount
	// (default simplecluster-kms), which fails closed if not mounted in OpenBao.
	return "", nil
}

func normalizeMountPath(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "auth/")
	s = strings.Trim(s, "/")
	return s
}

func verifyAccountOpenBaoSecret(ctx context.Context, tc *target.Client, obnsName, namespace, secretName string) error {
	obj, err := tc.Dynamic.Resource(coreSecretsGVR).Namespace(namespace).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read OpenBao AppRole Secret %s/%s: %w", namespace, secretName, err)
	}
	labels := obj.GetLabels()
	if labels[openBaoOperatorManagedByLabel] != openBaoOperatorName || labels[openBaoOperatorInstanceLabel] != obnsName {
		return fmt.Errorf("secret %s/%s is not owned by OpenBaoNamespace %q (expected labels %s=%s, %s=%s)",
			namespace, secretName, obnsName,
			openBaoOperatorManagedByLabel, openBaoOperatorName,
			openBaoOperatorInstanceLabel, obnsName)
	}
	data, _, _ := unstructured.NestedStringMap(obj.Object, "data")
	roleB64 := strings.TrimSpace(data["role-id"])
	secretB64 := strings.TrimSpace(data["secret-id"])
	roleBytes, rerr := base64.StdEncoding.DecodeString(roleB64)
	secretBytes, serr := base64.StdEncoding.DecodeString(secretB64)
	if rerr != nil || serr != nil || len(strings.TrimSpace(string(roleBytes))) == 0 || len(strings.TrimSpace(string(secretBytes))) == 0 {
		return fmt.Errorf("secret %s/%s does not contain non-empty role-id and secret-id keys", namespace, secretName)
	}
	return nil
}

// failOpenBaoEncryption updates status when account OpenBao namespace discovery
// or override validation fails, without creating any child resources or falling
// back to another namespace or unencrypted storage.
func (r *SimpleClusterReconciler) failOpenBaoEncryption(
	ctx context.Context,
	sc *showroomv1alpha1.SimpleCluster,
	reason, msg string,
	requeue bool,
) (ctrl.Result, error) {
	patch := client.MergeFrom(sc.DeepCopy())
	sc.Status.Phase = showroomv1alpha1.PhasePending
	sc.Status.ObservedGeneration = sc.Generation
	apimeta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{
		Type:    showroomv1alpha1.ConditionEncryptionReady,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: msg,
	})
	apimeta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{
		Type:    showroomv1alpha1.ConditionError,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: msg,
	})
	apimeta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{
		Type:    showroomv1alpha1.ConditionReady,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: msg,
	})
	if err := r.Status().Patch(ctx, sc, patch); err != nil {
		return ctrl.Result{}, err
	}
	if requeue {
		return ctrl.Result{RequeueAfter: scRequeueWorking}, nil
	}
	// Bounded retry so repairable account prerequisites (accepting the
	// permission claim, creating/labelling an OpenBaoNamespace, enabling
	// Transit) recover without requiring a SimpleCluster spec mutation.
	return ctrl.Result{RequeueAfter: scRequeueReady}, nil
}

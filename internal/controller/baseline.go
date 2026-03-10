package controller

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	guardiov1alpha1 "github.com/CATDOGME/namespace-guardian/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// --------------------------------------
// BaselineSpec
// --------------------------------------

type BaselineSpec struct {
	Tenant     string
	Env        string
	OwnerGroup string
	TenantObj  *guardiov1alpha1.Tenant

	RequestName string
}

// --------------------------------------
// Helpers: labels/annotations
// --------------------------------------

func baselineLabels(spec BaselineSpec) map[string]string {
	return map[string]string{
		guardiov1alpha1.LabelManaged: "true",
		guardiov1alpha1.LabelTenant:  spec.Tenant,
		guardiov1alpha1.LabelEnv:     spec.Env,

		guardiov1alpha1.LabelOwnerGroupHash: guardiov1alpha1.ShortHash16(spec.OwnerGroup),
		guardiov1alpha1.LabelRequestHash:    guardiov1alpha1.ShortHash16(spec.RequestName),
	}
}

func mergeLabels(dst, src map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range dst {
		out[k] = v
	}
	for k, v := range src {
		out[k] = v
	}
	return out
}

func ensureBaselineMeta(obj metav1.Object, spec BaselineSpec) {
	obj.SetLabels(mergeLabels(obj.GetLabels(), baselineLabels(spec)))

	ann := obj.GetAnnotations()
	if ann == nil {
		ann = map[string]string{}
	}
	ann[guardiov1alpha1.AnnOwnerGroupRaw] = spec.OwnerGroup
	ann[guardiov1alpha1.AnnRequestRaw] = spec.RequestName
	obj.SetAnnotations(ann)
}

func protoPtr(p corev1.Protocol) *corev1.Protocol { return &p }
func intstrPtr(n int32) *intstr.IntOrString {
	v := intstr.IntOrString{Type: intstr.Int, IntVal: n}
	return &v
}

func deleteIfExists(ctx context.Context, c client.Client, obj client.Object) error {
	key := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}
	tmp := obj.DeepCopyObject().(client.Object)
	if err := c.Get(ctx, key, tmp); err != nil {
		return client.IgnoreNotFound(err)
	}
	return c.Delete(ctx, tmp)
}

// --------------------------------------
// Effective selection from Tenant.spec.baseline
// --------------------------------------

func selectTenantBaseline(t *guardiov1alpha1.Tenant) *guardiov1alpha1.TenantBaselineSpec {
	if t == nil {
		return nil
	}
	return t.Spec.Baseline
}

// ---- RBAC

func selectRBACRoles(t *guardiov1alpha1.Tenant) (ownerRole, adminRole string) {
	ownerRole = guardiov1alpha1.DefaultOwnerClusterRole
	adminRole = guardiov1alpha1.DefaultAdminClusterRole

	b := selectTenantBaseline(t)
	if b == nil || b.RBAC == nil {
		return
	}
	if strings.TrimSpace(b.RBAC.OwnerClusterRole) != "" {
		ownerRole = b.RBAC.OwnerClusterRole
	}
	if strings.TrimSpace(b.RBAC.AdminClusterRole) != "" {
		adminRole = b.RBAC.AdminClusterRole
	}
	return
}

// ---- Quota

func selectQuotaHard(t *guardiov1alpha1.Tenant, env string) (guardiov1alpha1.QuotaHard, bool) {
	b := selectTenantBaseline(t)
	if b == nil || b.Quota == nil {
		return guardiov1alpha1.QuotaHard{}, false
	}
	if b.Quota.ByEnv != nil {
		if q, ok := b.Quota.ByEnv[env]; ok {
			return q, true
		}
	}
	return b.Quota.Default, true
}

func quotaHardToResourceList(q guardiov1alpha1.QuotaHard) (corev1.ResourceList, error) {
	out := corev1.ResourceList{}
	put := func(name corev1.ResourceName, s string) error {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil
		}
		qty, err := resource.ParseQuantity(s)
		if err != nil {
			return fmt.Errorf("invalid quantity for %s=%q: %w", name, s, err)
		}
		out[name] = qty
		return nil
	}

	_ = put(corev1.ResourceRequestsCPU, q.RequestsCPU)
	_ = put(corev1.ResourceRequestsMemory, q.RequestsMemory)
	_ = put(corev1.ResourceLimitsCPU, q.LimitsCPU)
	_ = put(corev1.ResourceLimitsMemory, q.LimitsMemory)

	_ = put(corev1.ResourcePods, q.Pods)
	_ = put(corev1.ResourceServices, q.Services)
	_ = put(corev1.ResourceName("configmaps"), q.ConfigMaps)
	_ = put(corev1.ResourceName("secrets"), q.Secrets)
	_ = put(corev1.ResourcePersistentVolumeClaims, q.PersistentVolumeClaims)

	if strings.TrimSpace(q.NvidiaGPU) != "" {
		_ = put(corev1.ResourceName("nvidia.com/gpu"), q.NvidiaGPU)
	}
	return out, nil
}

func defaultGlobalResourceQuota() corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceRequestsCPU:            resource.MustParse("8"),
		corev1.ResourceRequestsMemory:         resource.MustParse("16Gi"),
		corev1.ResourceLimitsCPU:              resource.MustParse("16"),
		corev1.ResourceLimitsMemory:           resource.MustParse("32Gi"),
		corev1.ResourcePods:                   resource.MustParse("100"),
		corev1.ResourceServices:               resource.MustParse("20"),
		corev1.ResourceName("configmaps"):     resource.MustParse("200"),
		corev1.ResourceName("secrets"):        resource.MustParse("200"),
		corev1.ResourcePersistentVolumeClaims: resource.MustParse("20"),
	}
}

// ---- LimitRange

func selectLimitRangeHard(t *guardiov1alpha1.Tenant, env string) (*guardiov1alpha1.LimitRangeHard, bool) {
	b := selectTenantBaseline(t)
	if b == nil || b.LimitRange == nil {
		return nil, false
	}
	if b.LimitRange.ByEnv != nil {
		if lr, ok := b.LimitRange.ByEnv[env]; ok {
			return &lr, true
		}
	}
	lr := b.LimitRange.Default
	return &lr, true
}

func defaultGlobalLimitRangeItem() corev1.LimitRangeItem {
	return corev1.LimitRangeItem{
		Type: corev1.LimitTypeContainer,
		DefaultRequest: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
		Default: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("1"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
	}
}

func limitRangeHardToItem(lr *guardiov1alpha1.LimitRangeHard) (corev1.LimitRangeItem, error) {
	item := corev1.LimitRangeItem{Type: corev1.LimitTypeContainer}

	put := func(dst corev1.ResourceList, name corev1.ResourceName, s string) error {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil
		}
		q, err := resource.ParseQuantity(s)
		if err != nil {
			return fmt.Errorf("invalid limitrange quantity for %s=%q: %w", name, s, err)
		}
		dst[name] = q
		return nil
	}

	item.DefaultRequest = corev1.ResourceList{}
	item.Default = corev1.ResourceList{}
	item.Max = corev1.ResourceList{}
	item.Min = corev1.ResourceList{}

	if err := put(item.DefaultRequest, corev1.ResourceCPU, lr.DefaultRequestCPU); err != nil {
		return item, err
	}
	if err := put(item.DefaultRequest, corev1.ResourceMemory, lr.DefaultRequestMemory); err != nil {
		return item, err
	}
	if err := put(item.Default, corev1.ResourceCPU, lr.DefaultLimitCPU); err != nil {
		return item, err
	}
	if err := put(item.Default, corev1.ResourceMemory, lr.DefaultLimitMemory); err != nil {
		return item, err
	}
	if err := put(item.Max, corev1.ResourceCPU, lr.MaxCPU); err != nil {
		return item, err
	}
	if err := put(item.Max, corev1.ResourceMemory, lr.MaxMemory); err != nil {
		return item, err
	}
	if err := put(item.Min, corev1.ResourceCPU, lr.MinCPU); err != nil {
		return item, err
	}
	if err := put(item.Min, corev1.ResourceMemory, lr.MinMemory); err != nil {
		return item, err
	}
	return item, nil
}

// ---- NetworkPolicy (profile + cidrs + byEnv)

type effectiveNP struct {
	profile string
	cidrs   []string
}

func selectEffectiveNP(t *guardiov1alpha1.Tenant, env string) (*effectiveNP, bool) {
	b := selectTenantBaseline(t)
	if b == nil || b.NetworkPolicy == nil {
		return nil, false
	}
	np := b.NetworkPolicy

	e := &effectiveNP{
		profile: np.Profile,
		cidrs:   append([]string{}, np.AllowEgressCIDRs...),
	}
	if np.ByEnv != nil {
		if ov, ok := np.ByEnv[env]; ok {
			if strings.TrimSpace(ov.Profile) != "" {
				e.profile = ov.Profile
			}
			if ov.AllowEgressCIDRs != nil {
				e.cidrs = append([]string{}, ov.AllowEgressCIDRs...)
			}
		}
	}
	if strings.TrimSpace(e.profile) == "" {
		e.profile = guardiov1alpha1.NPProfileStandard
	}
	return e, true
}

func validateCIDRs(cidrs []string) error {
	for _, c := range cidrs {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		// 很轻量的校验：交给 apiserver 更严格校验也可以，这里先避免明显垃圾
		if !strings.Contains(c, "/") {
			return fmt.Errorf("invalid CIDR %q", c)
		}
	}
	return nil
}

// --------------------------------------
// Public entry
// --------------------------------------

// EnsureBaseline 在 namespace 内创建/更新：RBAC + Quota + LimitRange + NetworkPolicy
func EnsureBaseline(ctx context.Context, c client.Client, namespace string, spec BaselineSpec) error {
	// 1) RBAC：ownerGroup -> ownerRole
	if err := ensureOwnerRoleBinding(ctx, c, namespace, spec); err != nil {
		return fmt.Errorf("ensure owner rolebinding: %w", err)
	}

	// 2) RBAC：adminGroup -> adminRole
	if err := ensureTenantAdminRoleBinding(ctx, c, namespace, spec); err != nil {
		return fmt.Errorf("ensure tenant admin rolebinding: %w", err)
	}

	// 3) ResourceQuota
	if err := ensureResourceQuota(ctx, c, namespace, spec); err != nil {
		return fmt.Errorf("ensure resourcequota: %w", err)
	}

	// 4) LimitRange
	if err := ensureLimitRange(ctx, c, namespace, spec); err != nil {
		return fmt.Errorf("ensure limitrange: %w", err)
	}

	// 5) NetworkPolicy（按 tenant profile）
	if err := ensureNetworkPolicies(ctx, c, namespace, spec); err != nil {
		return fmt.Errorf("ensure networkpolicies: %w", err)
	}

	return nil
}

// --------------------------------------
// RBAC
// --------------------------------------

func ensureOwnerRoleBinding(ctx context.Context, c client.Client, ns string, spec BaselineSpec) error {
	name := "guardian-owner"
	ownerRole, _ := selectRBACRoles(spec.TenantObj)

	rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	_, err := controllerutil.CreateOrUpdate(ctx, c, rb, func() error {
		ensureBaselineMeta(&rb.ObjectMeta, spec)
		rb.Subjects = []rbacv1.Subject{{
			Kind:     rbacv1.GroupKind,
			APIGroup: rbacv1.GroupName,
			Name:     spec.OwnerGroup,
		}}
		rb.RoleRef = rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "ClusterRole",
			Name:     ownerRole,
		}
		return nil
	})
	return err
}

func ensureTenantAdminRoleBinding(ctx context.Context, c client.Client, ns string, spec BaselineSpec) error {
	name := "guardian-tenant-admin"
	adminGroup := spec.Tenant + ":ns-admin"
	_, adminRole := selectRBACRoles(spec.TenantObj)

	rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	_, err := controllerutil.CreateOrUpdate(ctx, c, rb, func() error {
		ensureBaselineMeta(&rb.ObjectMeta, spec)
		rb.Subjects = []rbacv1.Subject{{
			Kind:     rbacv1.GroupKind,
			APIGroup: rbacv1.GroupName,
			Name:     adminGroup,
		}}
		rb.RoleRef = rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "ClusterRole",
			Name:     adminRole,
		}
		return nil
	})
	return err
}

// --------------------------------------
// Quota
// --------------------------------------

func ensureResourceQuota(ctx context.Context, c client.Client, ns string, spec BaselineSpec) error {
	name := "guardian-rq-default"
	rq := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}

	_, err := controllerutil.CreateOrUpdate(ctx, c, rq, func() error {
		ensureBaselineMeta(&rq.ObjectMeta, spec)

		hard := corev1.ResourceList{}

		if spec.TenantObj != nil {
			q, ok := selectQuotaHard(spec.TenantObj, spec.Env)
			if ok {
				rl, err := quotaHardToResourceList(q)
				if err != nil {
					return err
				}
				hard = rl
			}
		}
		if len(hard) == 0 {
			hard = defaultGlobalResourceQuota()
		}
		rq.Spec.Hard = hard
		return nil
	})
	return err
}

// --------------------------------------
// LimitRange
// --------------------------------------

func ensureLimitRange(ctx context.Context, c client.Client, ns string, spec BaselineSpec) error {
	name := "guardian-lr-default"
	lr := &corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}

	_, err := controllerutil.CreateOrUpdate(ctx, c, lr, func() error {
		ensureBaselineMeta(&lr.ObjectMeta, spec)

		item := defaultGlobalLimitRangeItem()
		if spec.TenantObj != nil {
			if hard, ok := selectLimitRangeHard(spec.TenantObj, spec.Env); ok && hard != nil {
				it, err := limitRangeHardToItem(hard)
				if err != nil {
					return err
				}
				// 如果 tenant 配置基本为空，也允许 fallback
				if len(it.Default) != 0 || len(it.DefaultRequest) != 0 || len(it.Max) != 0 || len(it.Min) != 0 {
					item = it
				}
			}
		}

		lr.Spec.Limits = []corev1.LimitRangeItem{item}
		return nil
	})
	return err
}

// --------------------------------------
// NetworkPolicy (profile-driven)
// --------------------------------------

const (
	npDefaultDenyName      = "guardian-np-default-deny"
	npAllowDNSName         = "guardian-np-allow-dns"
	npAllowSameNSName      = "guardian-np-allow-same-namespace"
	npAllowEgressCIDRsName = "guardian-np-allow-egress-cidrs"
)

func ensureNetworkPolicies(ctx context.Context, c client.Client, ns string, spec BaselineSpec) error {
	// 默认 profile：standard
	profile := guardiov1alpha1.NPProfileStandard
	cidrs := []string(nil)

	if spec.TenantObj != nil {
		if e, ok := selectEffectiveNP(spec.TenantObj, spec.Env); ok && e != nil {
			profile = e.profile
			cidrs = e.cidrs
		}
	}

	// open：不下发任何默认隔离（同时清理我们管理的几个 NP，避免残留）
	if profile == guardiov1alpha1.NPProfileOpen {
		_ = deleteIfExists(ctx, c, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: npDefaultDenyName, Namespace: ns}})
		_ = deleteIfExists(ctx, c, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: npAllowDNSName, Namespace: ns}})
		_ = deleteIfExists(ctx, c, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: npAllowSameNSName, Namespace: ns}})
		_ = deleteIfExists(ctx, c, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: npAllowEgressCIDRsName, Namespace: ns}})
		return nil
	}

	// strict / standard 都需要 default deny + allow dns
	if err := ensureNPDefaultDeny(ctx, c, ns, spec); err != nil {
		return err
	}
	if err := ensureNPAllowDNS(ctx, c, ns, spec); err != nil {
		return err
	}

	// allow egress CIDRs（可选）
	if len(cidrs) > 0 {
		if err := validateCIDRs(cidrs); err != nil {
			return err
		}
		if err := ensureNPAllowEgressCIDRs(ctx, c, ns, spec, cidrs); err != nil {
			return err
		}
	} else {
		_ = deleteIfExists(ctx, c, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: npAllowEgressCIDRsName, Namespace: ns}})
	}

	// standard：额外允许同 namespace 互通；strict：不允许
	if profile == guardiov1alpha1.NPProfileStandard {
		return ensureNPAllowSameNamespace(ctx, c, ns, spec)
	}
	// strict：确保 same-namespace 的 policy 不存在
	_ = deleteIfExists(ctx, c, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: npAllowSameNSName, Namespace: ns}})
	return nil
}

func ensureNPDefaultDeny(ctx context.Context, c client.Client, ns string, spec BaselineSpec) error {
	np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: npDefaultDenyName, Namespace: ns}}
	_, err := controllerutil.CreateOrUpdate(ctx, c, np, func() error {
		ensureBaselineMeta(&np.ObjectMeta, spec)
		np.Spec.PodSelector = metav1.LabelSelector{} // all pods
		np.Spec.PolicyTypes = []networkingv1.PolicyType{
			networkingv1.PolicyTypeIngress,
			networkingv1.PolicyTypeEgress,
		}
		np.Spec.Ingress = nil
		np.Spec.Egress = nil
		return nil
	})
	return err
}

func ensureNPAllowDNS(ctx context.Context, c client.Client, ns string, spec BaselineSpec) error {
	np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: npAllowDNSName, Namespace: ns}}
	_, err := controllerutil.CreateOrUpdate(ctx, c, np, func() error {
		ensureBaselineMeta(&np.ObjectMeta, spec)
		np.Spec.PodSelector = metav1.LabelSelector{} // all pods
		np.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}

		np.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{
			To: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"kubernetes.io/metadata.name": "kube-system",
					},
				},
			}},
			Ports: []networkingv1.NetworkPolicyPort{
				{Protocol: protoPtr(corev1.ProtocolUDP), Port: intstrPtr(53)},
				{Protocol: protoPtr(corev1.ProtocolTCP), Port: intstrPtr(53)},
			},
		}}
		return nil
	})
	return err
}

func ensureNPAllowSameNamespace(ctx context.Context, c client.Client, ns string, spec BaselineSpec) error {
	np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: npAllowSameNSName, Namespace: ns}}
	_, err := controllerutil.CreateOrUpdate(ctx, c, np, func() error {
		ensureBaselineMeta(&np.ObjectMeta, spec)
		np.Spec.PodSelector = metav1.LabelSelector{} // all pods
		np.Spec.PolicyTypes = []networkingv1.PolicyType{
			networkingv1.PolicyTypeIngress,
			networkingv1.PolicyTypeEgress,
		}
		sameNSPeer := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}}
		np.Spec.Ingress = []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{sameNSPeer}}}
		np.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{To: []networkingv1.NetworkPolicyPeer{sameNSPeer}}}
		return nil
	})
	return err
}

func ensureNPAllowEgressCIDRs(ctx context.Context, c client.Client, ns string, spec BaselineSpec, cidrs []string) error {
	np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: npAllowEgressCIDRsName, Namespace: ns}}
	_, err := controllerutil.CreateOrUpdate(ctx, c, np, func() error {
		ensureBaselineMeta(&np.ObjectMeta, spec)
		np.Spec.PodSelector = metav1.LabelSelector{} // all pods
		np.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}

		peers := make([]networkingv1.NetworkPolicyPeer, 0, len(cidrs))
		for _, c := range cidrs {
			c = strings.TrimSpace(c)
			if c == "" {
				continue
			}
			peers = append(peers, networkingv1.NetworkPolicyPeer{
				IPBlock: &networkingv1.IPBlock{CIDR: c},
			})
		}
		np.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{To: peers}}
		return nil
	})
	return err
}

// 可选：如果你启用 namespaceNamePattern，这里是个复用工具
func mustMatchPattern(pattern, name string) error {
	if strings.TrimSpace(pattern) == "" {
		return nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return fmt.Errorf("invalid namespaceNamePattern: %w", err)
	}
	if !re.MatchString(name) {
		return fmt.Errorf("namespace name %q not match pattern %q", name, pattern)
	}
	return nil
}

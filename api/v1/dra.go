package v1

import (
	"fmt"
	"strings"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/consts"
)

const defaultDeviceClassName = "sriov"

// PolicyResourceValidator checks resource names, supported selectors, and
// pool-wide device types. Callers supply only policies in the operator namespace
// and exclude the old version of a policy being updated.
// +kubebuilder:object:generate=false
type PolicyResourceValidator struct {
	draEnabled       bool
	poolsByClassName map[string]*resourcePoolState
	issues           map[string]error
}

// resourcePoolState collects settings from node policies under the generated
// DeviceClass name. The driver field supplies the VF binding for the DeviceClass.
// The reference supplies the NAD attributes for the pool's DeviceAttributes object.
type resourcePoolState struct {
	resourceName    string
	driver          string
	owner           string
	policyNames     []string
	reference       *NetworkAttachmentDefinitionReference
	declaredBy      []string
	mappingConflict error
	issue           error
}

// NewPolicyResourceValidator creates a validator for the provider selected by the feature gate.
func (cr *SriovOperatorConfig) NewPolicyResourceValidator() *PolicyResourceValidator {
	return newPolicyResourceValidator(cr.Spec.FeatureGates[consts.DynamicResourceAllocationFeatureGate])
}

func newPolicyResourceValidator(draEnabled bool) *PolicyResourceValidator {
	return &PolicyResourceValidator{
		draEnabled:       draEnabled,
		poolsByClassName: make(map[string]*resourcePoolState),
		issues:           make(map[string]error),
	}
}

// Add validates a policy before adding its resource to the shared configuration.
// Each policy name must be added at most once, except that a policy rejected by
// policy-local validation may be corrected and retried. Shared conflicts are
// recorded against every policy participating in the affected DeviceClass.
func (v *PolicyResourceValidator) Add(policy *SriovNetworkNodePolicy) error {
	return v.add(policy, true)
}

// AddForAdmission validates the policy while allowing a pool's NAD declarations
// to be updated one at a time. Reconciliation checks their agreement.
func (v *PolicyResourceValidator) AddForAdmission(policy *SriovNetworkNodePolicy) error {
	return v.add(policy, false)
}

func (v *PolicyResourceValidator) add(policy *SriovNetworkNodePolicy, compareMappings bool) error {
	// The deprecated default policy is ignored by both resource renderers.
	if policy.Name == consts.DefaultPolicyName {
		return nil
	}
	delete(v.issues, policy.Name)
	resourceName := policy.Spec.ResourceName
	if err := ValidateResourceName(resourceName); err != nil {
		return v.recordPolicyIssue(policy.Name, fmt.Errorf("policy %q: %w", policy.Name, err))
	}

	// Selector constraints describe the generated DeviceClass and therefore apply
	// only while the DRA feature gate is enabled.
	if v.draEnabled {
		if policy.Spec.NicSelector.NetFilter != "" {
			return v.recordPolicyIssue(policy.Name, fmt.Errorf("policy %q: netFilter selector is not supported in DRA mode; use device-plugin mode", policy.Name))
		}
		for _, pfName := range policy.Spec.NicSelector.PfNames {
			if strings.Contains(pfName, "#") {
				return v.recordPolicyIssue(policy.Name, fmt.Errorf("policy %q: VF range in pfNames selector %q is not supported in DRA mode; use a whole PF name or device-plugin mode", policy.Name, pfName))
			}
		}
	}

	ref := policy.Spec.NetworkAttachmentDefinitionRef
	if ref != nil {
		if !v.draEnabled {
			return v.recordPolicyIssue(policy.Name, fmt.Errorf("policy %q: networkAttachmentDefinitionRef requires DRA mode", policy.Name))
		}
		if len(ref.Name) > resourceapi.DeviceAttributeMaxValueLength || len(validation.IsDNS1123Subdomain(ref.Name)) > 0 {
			return v.recordPolicyIssue(policy.Name, fmt.Errorf("policy %q: NAD name %q must be a DNS subdomain of at most %d bytes", policy.Name, ref.Name, resourceapi.DeviceAttributeMaxValueLength))
		}
		if ref.Namespace != "" && len(validation.IsDNS1123Label(ref.Namespace)) > 0 {
			return v.recordPolicyIssue(policy.Name, fmt.Errorf("policy %q: invalid NAD namespace %q", policy.Name, ref.Namespace))
		}
	}
	if !v.draEnabled {
		return nil
	}

	// DRA renders a DeviceClass from the resource name, so normalized names
	// must be unique.
	className := ResourceNameToDeviceClassName(resourceName)
	// An empty allocation driver preserves the kernel driver configured by
	// the config daemon, allowing different vendors' netdevices to share a resource.
	driver := ""
	if policy.Spec.DeviceType == consts.DeviceTypeVfioPci {
		driver = consts.DeviceTypeVfioPci
	}
	pool, found := v.poolsByClassName[className]
	if found {
		if pool.issue != nil {
			v.issues[policy.Name] = pool.issue
			pool.policyNames = append(pool.policyNames, policy.Name)
			return pool.issue
		}
		if pool.resourceName != resourceName {
			err := fmt.Errorf("resourceName %q in policy %q normalizes to the same DRA device class name %q as policy %q resourceName %q",
				resourceName, policy.Name, className, pool.owner, pool.resourceName)
			v.recordPoolIssue(pool, policy.Name, err)
			return err
		}
		if pool.driver != driver {
			err := fmt.Errorf("policies %q and %q have incompatible deviceType settings for DRA resource %q: vfio-pci and netdevice cannot share a DeviceClass",
				pool.owner, policy.Name, resourceName)
			v.recordPoolIssue(pool, policy.Name, err)
			return err
		}
	} else {
		pool = &resourcePoolState{resourceName: resourceName, driver: driver}
		v.poolsByClassName[className] = pool
	}
	// Compare NAD references declared by node policies sharing this resourceName.
	// For example, if one rail_a policy declares training/blue, rail-a-attrs
	// advertises that NAD for the pool. A second rail_a policy may omit the
	// reference or repeat training/blue. Declaring training/red conflicts.
	if compareMappings && ref != nil {
		if pool.reference != nil && *pool.reference != *ref {
			err := fmt.Errorf("DRA resource %q has conflicting networkAttachmentDefinitionRef declarations: policy %q selects name %q namespace %q, policy %q selects name %q namespace %q",
				resourceName, pool.declaredBy[0], pool.reference.Name, pool.reference.Namespace, policy.Name, ref.Name, ref.Namespace)
			pool.mappingConflict = err
			v.recordPoolIssue(pool, policy.Name, err)
			return err
		}
		pool.reference = ref
		pool.declaredBy = append(pool.declaredBy, policy.Name)
	}
	pool.owner = policy.Name
	pool.policyNames = append(pool.policyNames, policy.Name)
	return nil
}

// recordPolicyIssue records an issue that affects only one policy.
func (v *PolicyResourceValidator) recordPolicyIssue(policyName string, err error) error {
	v.issues[policyName] = err
	return err
}

// recordPoolIssue records a conflict against every policy grouped under the same DeviceClass name.
func (v *PolicyResourceValidator) recordPoolIssue(pool *resourcePoolState, policyName string, err error) {
	for _, relatedPolicyName := range pool.policyNames {
		v.issues[relatedPolicyName] = err
	}
	v.issues[policyName] = err
	pool.issue = err
	pool.policyNames = append(pool.policyNames, policyName)
}

// Issue returns the validation issue recorded for a policy after all related
// policies have been added. It returns nil when the policy is valid.
func (v *PolicyResourceValidator) Issue(policyName string) error {
	return v.issues[policyName]
}

// NetworkAttachmentMapping returns the pool reference and its declaring policies in
// insertion order. It returns an error only for conflicting NAD declarations.
// Use Issue to retrieve other policy validation errors.
func (v *PolicyResourceValidator) NetworkAttachmentMapping(resourceName string) (*NetworkAttachmentDefinitionReference, []string, error) {
	pool := v.poolsByClassName[ResourceNameToDeviceClassName(resourceName)]
	if pool == nil || pool.resourceName != resourceName {
		return nil, nil, nil
	}
	if pool.mappingConflict != nil {
		return nil, nil, pool.mappingConflict
	}
	// A pool error such as incompatible device types is already reported through
	// Issue. Add may then skip NAD declarations, so omit the incomplete mapping.
	if pool.issue != nil {
		return nil, nil, nil
	}
	return pool.reference, pool.declaredBy, nil
}

// DRAResourceConfig describes the shared allocation settings for one resource name.
// +kubebuilder:object:generate=false
type DRAResourceConfig struct {
	// Driver is the VF's PCI driver override in the generated DeviceClass.
	// A vfio-pci pool requests that binding at allocation. A netdevice pool leaves
	// it empty so the VF keeps the kernel driver configured on its node.
	Driver string
	// NetworkAttachmentDefinitionRef supplies the Multus network for the pool's DeviceAttributes.
	NetworkAttachmentDefinitionRef *NetworkAttachmentDefinitionReference
}

// PolicyDRAResources validates the entire policy set before returning pool settings.
func PolicyDRAResources(policies []SriovNetworkNodePolicy) (map[string]DRAResourceConfig, error) {
	validator := newPolicyResourceValidator(true)
	for i := range policies {
		if err := validator.Add(&policies[i]); err != nil {
			return nil, err
		}
	}
	resources := make(map[string]DRAResourceConfig, len(validator.poolsByClassName))
	for _, pool := range validator.poolsByClassName {
		resources[pool.resourceName] = DRAResourceConfig{Driver: pool.driver, NetworkAttachmentDefinitionRef: pool.reference}
	}
	return resources, nil
}

// PolicyResourceDrivers returns the allocation drivers of the validated DRA resources.
func PolicyResourceDrivers(policies []SriovNetworkNodePolicy) (map[string]string, error) {
	resources, err := PolicyDRAResources(policies)
	if err != nil {
		return nil, err
	}
	drivers := make(map[string]string, len(resources))
	for name, config := range resources {
		drivers[name] = config.Driver
	}
	return drivers, nil
}

// DeviceAttributesName returns the name of the operator-managed DeviceAttributes for a pool's DeviceClass.
func DeviceAttributesName(deviceClassName string) string {
	return deviceClassName + "-attrs"
}

// ResourceNameToDeviceClassName converts a policy resourceName to a DNS-subdomain-safe
// DeviceClass metadata.name (lowercase alnum + hyphens; leading/trailing hyphens stripped;
// empty falls back to "sriov").
func ResourceNameToDeviceClassName(resourceName string) string {
	s := strings.ReplaceAll(resourceName, "_", "-")
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else if r >= 'A' && r <= 'Z' {
			b.WriteRune(r + 32)
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		name = defaultDeviceClassName
	}
	return name
}

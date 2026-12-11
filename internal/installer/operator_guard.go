package installer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// keyVaultSecretsOfficerRole is the role infra/vault.bicep grants aks.operator on the database vault.
const keyVaultSecretsOfficerRole = "b86a8fe4-44ce-4948-aee5-eccb2c155cd7"

var errOperatorChanged = errors.New("aks.operator differs from the existing installation; restore its original objectId and principalType. Operator changes require a separately reviewed migration")

type clusterState struct {
	Name                 string
	DisableLocalAccounts bool
	AADProfile           *struct{ Managed, EnableAzureRBAC bool }
	AgentPoolProfiles    []struct {
		Name, VMSize string
		Count        int
		OSDiskType   string `json:"osDiskType"`
		OSDiskSizeGB int    `json:"osDiskSizeGb"`
		MaxPods      int    `json:"maxPods"`
	}
}

// guardWorkerPool rejects changes to settings AKS fixes when the microVM pool
// is created, before a deployment fails on them partway through.
func (a App) guardWorkerPool(cluster *clusterState) error {
	if cluster == nil {
		return nil
	}
	w := a.Config.AKS.WorkerPool
	for _, pool := range cluster.AgentPoolProfiles {
		if pool.Name != "microvm" {
			continue
		}
		maxPods := w.MaxPods
		if maxPods == 0 {
			// Bicep omits an unset limit, which only matches a pool on the AKS default.
			maxPods = AKSDefaultMaxPods
		}
		if !strings.EqualFold(pool.OSDiskType, w.osDiskType()) || pool.OSDiskSizeGB != w.osDiskSizeGB() ||
			pool.MaxPods != maxPods {
			return fmt.Errorf("the existing microVM pool has osDiskType %s, osDiskSizeGB %d and maxPods %d, which AKS cannot change; restore them in aks.workerPool, or destroy and recreate the installation",
				pool.OSDiskType, pool.OSDiskSizeGB, pool.MaxPods)
		}
	}
	return nil
}

func (a App) guardOperator(ctx context.Context) (*clusterState, error) {
	a.progress("Checking that the existing AKS operator and authentication mode have not changed")
	data, err := a.az(ctx, "aks", "list", "--resource-group", a.Config.Azure.ResourceGroup)
	if err != nil {
		return nil, fmt.Errorf("checking existing AKS authentication settings: %w", err)
	}
	var clusters []clusterState
	if err := json.Unmarshal(data, &clusters); err != nil {
		return nil, err
	}
	if clusters == nil {
		return nil, errors.New("Azure did not return an AKS cluster list; authentication mode is unverified")
	}
	for _, cluster := range clusters {
		if !strings.EqualFold(cluster.Name, a.Config.AKS.ClusterName) {
			continue
		}
		managed := a.Config.AKS.Operator != nil
		hasEntra := cluster.AADProfile != nil && (cluster.AADProfile.Managed || cluster.AADProfile.EnableAzureRBAC)
		modeMatches := !cluster.DisableLocalAccounts && !hasEntra
		if managed {
			modeMatches = cluster.DisableLocalAccounts && hasEntra && cluster.AADProfile.Managed && cluster.AADProfile.EnableAzureRBAC
		}
		if !modeMatches {
			return nil, errors.New("aks.operator would change the existing cluster authentication mode; restore the original operator settings. Authentication migration is not supported")
		}
		data, err := a.az(ctx, "deployment", "group", "show", "--resource-group", a.Config.Azure.ResourceGroup,
			"--name", "substrate-aks-"+a.Config.Installation.ID)
		if err != nil {
			return nil, fmt.Errorf("cannot verify the original AKS operator from the infrastructure deployment; restore the original configuration before retrying: %w", err)
		}
		var record struct {
			Properties struct {
				Parameters map[string]struct{ Value json.RawMessage }
			}
		}
		if err := json.Unmarshal(data, &record); err != nil {
			return nil, err
		}
		if err := a.checkDeployedOperator("existing infrastructure deployment", record.Properties.Parameters); err != nil {
			return nil, err
		}
		return &cluster, nil
	}
	if !a.Config.ManagedDatabase() {
		return nil, nil
	}
	// The database vault grants aks.operator before AKS exists, so an earlier failed run may already have granted another operator.
	return nil, a.guardVaultOperator(ctx)
}

// guardVaultOperator refuses when anyone other than aks.operator holds Key Vault
// Secrets Officer on an existing database vault. It reads the role assignments
// themselves because ARM prunes old deployment records.
func (a App) guardVaultOperator(ctx context.Context) error {
	c := a.Config
	unverified := fmt.Sprintf("cannot verify the operator of database Key Vault %s; check that you can read the vault and its role assignments in resource group %s, then retry",
		c.databaseVaultName(), c.Azure.ResourceGroup)
	// Read the vault directly: the resource list index can lag a vault created moments ago.
	data, err := a.az(ctx, "resource", "show", "--ids", c.databaseVaultID(), "--query", "id")
	if err != nil {
		if resourceNotFound(err) {
			return nil
		}
		return fmt.Errorf("%s: %w", unverified, err)
	}
	var vault string
	if err := json.Unmarshal(data, &vault); err != nil || vault == "" {
		return errors.New(unverified + ": invalid vault response")
	}
	// Filling names calls Microsoft Graph, which conditional access may block.
	data, err = a.az(ctx, "role", "assignment", "list", "--scope", c.databaseVaultID(),
		"--role", keyVaultSecretsOfficerRole, "--query", "[].principalId",
		"--fill-principal-name", "false", "--fill-role-definition-name", "false")
	if err != nil {
		return fmt.Errorf("%s: %w", unverified, err)
	}
	var principals []string
	if err := json.Unmarshal(data, &principals); err != nil || principals == nil {
		return errors.New(unverified + ": invalid role assignment listing")
	}
	for _, principal := range principals {
		if c.AKS.Operator == nil || !strings.EqualFold(principal, c.AKS.Operator.ObjectID) {
			return fmt.Errorf("%w. Principal %s holds Key Vault Secrets Officer on database Key Vault %s; if that grant was added by hand, remove it and retry",
				errOperatorChanged, principal, c.databaseVaultName())
		}
	}
	return nil
}

// resourceNotFound reports whether az failed only because the resource doesn't
// exist, not because its resource group is missing or it couldn't be read.
func resourceNotFound(err error) bool {
	for _, line := range strings.Split(err.Error(), "\n") {
		if strings.TrimSpace(line) == "Code: ResourceNotFound" || strings.HasPrefix(line, "ERROR: (ResourceNotFound)") {
			return true
		}
	}
	return false
}

func (a App) checkDeployedOperator(source string, parameters map[string]struct{ Value json.RawMessage }) error {
	id, present := parameters["operatorObjectId"]
	if !present {
		return fmt.Errorf("%s has no operator parameter; authentication consistency is unverified", source)
	}
	kind, present := parameters["operatorPrincipalType"]
	if !present {
		return fmt.Errorf("%s has no operator principal type; authentication consistency is unverified", source)
	}
	var objectID, principalType *string
	if err := json.Unmarshal(id.Value, &objectID); err != nil {
		return fmt.Errorf("reading deployed operator object ID: %w", err)
	}
	if err := json.Unmarshal(kind.Value, &principalType); err != nil {
		return fmt.Errorf("reading deployed operator principal type: %w", err)
	}
	if objectID == nil || principalType == nil {
		return fmt.Errorf("%s has null operator parameters; authentication consistency is unverified", source)
	}
	operator := a.Config.AKS.Operator
	if operator == nil && *objectID != "" || operator != nil && (!strings.EqualFold(operator.ObjectID, *objectID) || operator.PrincipalType != *principalType) {
		return errOperatorChanged
	}
	return nil
}

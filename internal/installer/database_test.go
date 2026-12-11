package installer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type vaultTestRunner struct {
	*scriptedRunner
	secret []byte
}

func (r *vaultTestRunner) Run(ctx context.Context, c Command) ([]byte, error) {
	if len(c.Args) < 4 || strings.Join(c.Args[:3], " ") != "az keyvault secret" {
		return r.scriptedRunner.Run(ctx, c)
	}
	r.calls = append(r.calls, c)
	if c.Args[3] != "list" && !c.SensitiveOutput {
		r.t.Fatal("Key Vault credential command is not confidential")
	}
	switch c.Args[3] {
	case "list":
		if c.SensitiveOutput || !strings.Contains(strings.Join(c.Args, " "), "--query [?name=='"+databaseSecretName+"'].id") {
			r.t.Fatal("metadata-only listing must retain diagnostics and project only secret IDs")
		}
		if r.secret == nil {
			return []byte("[]"), nil
		}
		return []byte(`["https://vault.vault.azure.net/secrets/database-credentials"]`), nil
	case "show":
		if r.secret == nil {
			return nil, errors.New("secret not found")
		}
		return json.Marshal(string(r.secret))
	case "set":
		if r.secret != nil {
			r.t.Fatal("retry overwrote existing Key Vault credentials")
		}
		if !strings.Contains(strings.Join(c.Args, " "), "--file /dev/stdin --encoding utf-8") {
			r.t.Fatal("Key Vault write did not use stdin")
		}
		r.secret = append([]byte{}, c.Input...)
		return []byte("{}"), nil
	default:
		r.t.Fatalf("unexpected Key Vault operation: %v", c.Args)
		return nil, nil
	}
}

func databaseTestRunner(t *testing.T, c Config, existing bool, replies ...reply) *vaultTestRunner {
	t.Helper()
	r := &vaultTestRunner{scriptedRunner: script(t, replies...)}
	if existing {
		s, err := newDatabaseSecrets(c)
		if err != nil {
			t.Fatal(err)
		}
		r.secret, err = json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func managedTestConfig(t *testing.T, backend DatabaseBackend) (Config, *DatabaseInfrastructure) {
	t.Helper()
	c := testConfig(t)
	c.Database = DatabaseConfig{Backend: backend, Location: "westus3"}
	// A separate operator shows that the vault grant does not follow the upload identity.
	c.AKS.Operator = &OperatorConfig{ObjectID: "44444444-4444-4444-8444-444444444444", PrincipalType: "Group"}
	kind, host := "Microsoft.DBforPostgreSQL/flexibleServers/", "pgexample.postgres.database.azure.com"
	return c, &DatabaseInfrastructure{
		Backend: backend, Location: c.Database.Location,
		ResourceID: "/subscriptions/" + c.Azure.SubscriptionID + "/resourceGroups/" + c.Azure.ResourceGroup + "/providers/" + kind + "pgexample",
		Host:       host, Name: "substrate", Schema: "substrate", EgressIP: "20.1.2.3",
	}
}

func TestDatabaseSelectionValidationAndLegacyDefault(t *testing.T) {
	for _, backend := range []DatabaseBackend{"", DatabaseBundled, DatabaseFlexible, "invalid"} {
		c := testConfig(t)
		c.Database = DatabaseConfig{Backend: backend}
		c.AKS.Operator = &OperatorConfig{ObjectID: "44444444-4444-4444-8444-444444444444", PrincipalType: "User"}
		if err := c.Validate(); (err != nil) != (backend == "invalid") {
			t.Fatalf("backend %q validation: %v", backend, err)
		}
		managed := backend == DatabaseFlexible
		c.AKS.Operator = nil
		if err := c.Validate(); managed != (err != nil && strings.Contains(err.Error(), "aks.operator")) {
			t.Fatalf("backend %q without an operator, who receives vault access: %v", backend, err)
		}
	}
	c := testConfig(t)
	c.Database.Location = "westus3"
	if c.Validate() == nil {
		t.Fatal("bundled accepted a managed database region")
	}
	c.Database = DatabaseConfig{Backend: DatabaseFlexible, Location: "invalid region"}
	if c.Validate() == nil {
		t.Fatal("managed database accepted an invalid region")
	}
}

func TestBundledRecordsOmitTheDatabaseSection(t *testing.T) {
	managed, _ := managedTestConfig(t, DatabaseFlexible)
	for _, tc := range []struct {
		name string
		c    Config
		want bool
	}{
		{"default", testConfig(t), false},
		{"explicit bundled", func() Config { c := testConfig(t); c.Database.Backend = DatabaseBundled; return c }(), false},
		{"managed", managed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Builds before managed PostgreSQL reject a record with an unknown database field.
			data, err := json.Marshal(tc.c)
			if err != nil || bytes.Contains(data, []byte(`"database"`)) != tc.want {
				t.Fatalf("database section present=%v, want %v: %v", !tc.want, tc.want, err)
			}
			path := filepath.Join(t.TempDir(), "installation.json")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			loaded, err := LoadConfig(path)
			if err != nil || databaseBackend(loaded) != databaseBackend(tc.c) {
				t.Fatalf("record did not round-trip its backend: %+v, %v", loaded.Database, err)
			}
		})
	}
}

func TestDatabaseSKUDefaultsAndValidation(t *testing.T) {
	load := func(t *testing.T, c Config) (Config, error) {
		t.Helper()
		data, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "installation.json")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(path)
	}
	managed, _ := managedTestConfig(t, DatabaseFlexible)
	if data, err := json.Marshal(managed); err != nil || bytes.Contains(data, []byte(`"sku"`)) {
		t.Fatalf("a record without a SKU must omit it: %v\n%s", err, data)
	}
	if c, err := load(t, managed); err != nil || c.Database.SKU != DefaultDatabaseSKU {
		t.Fatalf("record without a SKU did not load with the default: %+v, %v", c.Database, err)
	}
	if c, err := load(t, testConfig(t)); err != nil || c.Database.SKU != (DatabaseSKU{}) {
		t.Fatalf("bundled record gained a SKU: %+v, %v", c.Database, err)
	}
	for _, tc := range []struct {
		name string
		sku  DatabaseSKU
		want string
	}{
		{name: "memory optimized", sku: DatabaseSKU{Name: "Standard_E4ds_v5", Tier: "MemoryOptimized"}},
		{name: "burstable", sku: DatabaseSKU{Name: "Standard_B2s", Tier: "Burstable"}},
		{name: "missing tier", sku: DatabaseSKU{Name: "Standard_D4ads_v5"}, want: "database.sku.tier"},
		{name: "unknown tier", sku: DatabaseSKU{Name: "Standard_D4ads_v5", Tier: "Premium"}, want: "database.sku.tier"},
		{name: "missing name", sku: DatabaseSKU{Tier: "GeneralPurpose"}, want: "database.sku.name"},
		{name: "not a SKU name", sku: DatabaseSKU{Name: "D4ads_v5", Tier: "GeneralPurpose"}, want: "database.sku.name"},
		{name: "injection", sku: DatabaseSKU{Name: "Standard_D4ads_v5'", Tier: "GeneralPurpose"}, want: "database.sku.name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := managed
			c.Database.SKU = tc.sku
			got, err := load(t, c)
			if tc.want == "" {
				if err != nil || got.Database.SKU != tc.sku {
					t.Fatalf("valid SKU was not kept: %+v, %v", got.Database, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
	bundled := testConfig(t)
	bundled.Database.SKU = DefaultDatabaseSKU
	if err := bundled.Validate(); err == nil || !strings.Contains(err.Error(), "only valid for managed") {
		t.Fatalf("bundled PostgreSQL accepted a database SKU: %v", err)
	}
}

func TestManagedDatabaseOutputsAreBoundToTheInstallation(t *testing.T) {
	for _, backend := range []DatabaseBackend{DatabaseFlexible} {
		t.Run(string(backend), func(t *testing.T) {
			c, db := managedTestConfig(t, backend)
			if err := validateDatabaseInfrastructure(c, db); err != nil {
				t.Fatal(err)
			}
			canonical := *db
			canonical.ResourceID = strings.ReplaceAll(canonical.ResourceID, "Microsoft.DBforPostgreSQL", "Microsoft.DBForPostgreSQL")
			if err := validateDatabaseInfrastructure(c, &canonical); err != nil {
				t.Fatalf("ARM's case-insensitive resource ID was rejected: %v", err)
			}
			i := testInfrastructure()
			bundled := fingerprint(c, i)
			i.Database = db
			if fingerprint(c, i) == bundled {
				t.Fatal("managed identity did not affect installation fingerprint")
			}
			for _, change := range []func(*DatabaseInfrastructure){
				func(d *DatabaseInfrastructure) { d.Backend = DatabaseBundled },
				func(d *DatabaseInfrastructure) { d.ResourceID += "/unexpected" },
				func(d *DatabaseInfrastructure) { d.Host = "attacker.example" },
				func(d *DatabaseInfrastructure) { d.Host += ":5432" },
				func(d *DatabaseInfrastructure) { d.EgressIP = "0.0.0.0" },
				func(d *DatabaseInfrastructure) { d.Name = "postgres" },
			} {
				altered := *db
				change(&altered)
				if validateDatabaseInfrastructure(c, &altered) == nil {
					t.Fatalf("accepted inconsistent output: %+v", altered)
				}
			}
			if validateDatabaseInfrastructure(c, nil) == nil {
				t.Fatal("managed backend accepted bundled outputs")
			}
			c.Database = DatabaseConfig{Backend: DatabaseBundled}
			if validateDatabaseInfrastructure(c, db) == nil {
				t.Fatal("bundled backend adopted a managed database")
			}
		})
	}
}

func TestDatabaseCredentialsPersistInVaultWithoutLocalFilesOrRotation(t *testing.T) {
	for _, backend := range []DatabaseBackend{DatabaseFlexible} {
		t.Run(string(backend), func(t *testing.T) {
			c, _ := managedTestConfig(t, backend)
			r := databaseTestRunner(t, c, false, reply{contains: "deployment sub list", output: "[]"})
			a := App{Config: c, Runner: r}
			first, err := a.databaseCredentials(t.Context(), true)
			if err != nil {
				t.Fatal(err)
			}
			second, err := a.databaseCredentials(t.Context(), true)
			if err != nil || first != second {
				t.Fatalf("retry rotated credentials: %v", err)
			}
			for _, cmd := range r.calls {
				for _, secret := range []string{first.Admin, first.Owner, first.ReadWrite} {
					if strings.Contains(strings.Join(cmd.Args, " "), secret) {
						t.Fatal("credential leaked into argv")
					}
				}
			}
			assertNoPersistedCredentials(t, c, first)
			a.Config.Database.Location = "anotherregion"
			if _, err := a.databaseCredentials(t.Context(), true); err == nil {
				t.Fatal("different database reused credentials")
			}
			r.secret = nil
			r.replies = append(r.replies, reply{contains: "deployment sub list", output: `["existing-deployment"]`})
			if _, err := a.databaseCredentials(t.Context(), true); err == nil {
				t.Fatal("lost credentials were replaced after provisioning")
			}
		})
	}
}

func TestDatabaseVaultFailuresNeverRegenerateCredentials(t *testing.T) {
	c, _ := managedTestConfig(t, DatabaseFlexible)
	for _, tc := range []struct {
		name    string
		create  bool
		replies []reply
	}{
		{"access denied", true, []reply{{contains: "keyvault secret list", err: errors.New("access denied")}}},
		{"network unavailable", true, []reply{{contains: "keyvault secret list", err: errors.New("network unavailable")}}},
		{"invalid listing", true, []reply{{contains: "keyvault secret list", output: "null"}}},
		{"missing on install", false, []reply{{contains: "keyvault secret list", output: "[]"}}},
		{"missing after deployment", true, []reply{
			{contains: "keyvault secret list", output: "[]"},
			{contains: "deployment sub list", output: `["submitted"]`},
		}},
		{"invalid deployment listing", true, []reply{
			{contains: "keyvault secret list", output: "[]"},
			{contains: "deployment sub list", output: "null"},
		}},
		{"invalid saved value", true, []reply{
			{contains: "keyvault secret list", output: `["secret-id"]`},
			{contains: "keyvault secret show", output: `"invalid"`},
		}},
		{"disabled secret", true, []reply{
			{contains: "keyvault secret list", output: `["secret-id"]`},
			{contains: "keyvault secret show", err: errors.New("disabled")},
		}},
		{"write failed", true, []reply{
			{contains: "keyvault secret list", output: "[]"},
			{contains: "deployment sub list", output: "[]"},
			{contains: "keyvault secret set", err: errors.New("write failed")},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := script(t, tc.replies...)
			if _, err := (App{Config: c, Runner: r}).databaseCredentials(t.Context(), tc.create); err == nil {
				t.Fatal("invalid or unavailable credentials became success")
			}
			if workspaceHasState(t, c) {
				t.Fatal("failure wrote local installation state")
			}
		})
	}
}

func TestDatabaseVaultAccessWaitsForPropagationWithoutCredentials(t *testing.T) {
	for _, message := range []string{"ForbiddenByRbac", "Caller is not authorized to perform action on resource",
		"Name or service not known", "Temporary failure in name resolution",
		"nodename nor servname provided, or not known", "No address associated with hostname"} {
		t.Run(message, func(t *testing.T) {
			c, _ := managedTestConfig(t, DatabaseFlexible)
			pending := errors.New(message)
			r := script(t, reply{contains: "keyvault secret list", err: pending},
				reply{contains: "keyvault secret list", err: pending},
				reply{contains: "keyvault secret list", output: "[]"})
			var progress []string
			a := App{Config: c, Runner: r, Progress: func(message string, _ ...any) { progress = append(progress, message) }}
			if err := a.waitDatabaseVaultAccess(t.Context(), 0, time.Minute); err != nil {
				t.Fatal(err)
			}
			if len(progress) != 1 || !strings.Contains(progress[0], "Waiting") {
				t.Fatalf("readiness retries were silent or excessively logged: %v", progress)
			}
			for _, command := range r.calls {
				if command.SensitiveOutput || len(command.Input) != 0 ||
					!strings.Contains(strings.Join(command.Args, " "), "--query [?name=='"+databaseSecretName+"'].id") {
					t.Fatal("access probe hid diagnostics or handled more than secret identifiers")
				}
			}
		})
	}
}

func TestDatabaseVaultAccessDoesNotRetryPermanentOrInvalidResponses(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		err          error
	}{
		{"authentication", "", errors.New("run az login")},
		{"firewall", "", errors.New("ForbiddenByFirewall")},
		{"malformed response", "null", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := managedTestConfig(t, DatabaseFlexible)
			r := script(t, reply{contains: "keyvault secret list", output: tc.output, err: tc.err})
			err := (App{Config: c, Runner: r}).waitDatabaseVaultAccess(t.Context(), 0, time.Minute)
			if err == nil || (tc.err != nil && !errors.Is(err, tc.err)) {
				t.Fatalf("invalid access became success or lost the original error: %v", err)
			}
		})
	}
}

func TestDatabaseVaultAccessWaitIsBounded(t *testing.T) {
	c, _ := managedTestConfig(t, DatabaseFlexible)
	pending := errors.New("ForbiddenByRbac")
	r := script(t, reply{contains: "keyvault secret list", err: pending})
	err := (App{Config: c, Runner: r}).waitDatabaseVaultAccess(t.Context(), time.Hour, time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, pending) {
		t.Fatalf("wait did not preserve the deadline and underlying access error: %v", err)
	}
	// Denied access names who holds the grant, and warns that granting another
	// identity would make guardVaultOperator refuse the installation.
	for _, want := range []string{"Key Vault Secrets Officer", c.databaseVaultName(), c.AKS.Operator.ObjectID,
		"plan and provision refuse"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("access error does not mention %q: %v", want, err)
		}
	}
	unreachable := errors.New("temporary failure in name resolution")
	r = script(t, reply{contains: "keyvault secret list", err: unreachable})
	err = (App{Config: c, Runner: r}).waitDatabaseVaultAccess(t.Context(), time.Hour, time.Millisecond)
	if !errors.Is(err, unreachable) || strings.Contains(err.Error(), "Secrets Officer") {
		t.Fatalf("a DNS wait was reported as a missing grant: %v", err)
	}
}

func TestManagedProvisionWaitsForVaultAccessBeforeCredentials(t *testing.T) {
	c, _ := managedTestConfig(t, DatabaseFlexible)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	base := script(t, accountReply(c), targetReply(), databaseRegionReply(c.Database.Backend),
		reply{contains: "group exists", output: "false"}, reply{contains: c.deploymentName() + "-vault"})
	pending := errors.New("ForbiddenByRbac")
	runner := databaseRunnerFunc(func(ctx context.Context, command Command) ([]byte, error) {
		if strings.Contains(strings.Join(command.Args, " "), "keyvault secret list") {
			cancel()
			return nil, pending
		}
		return base.Run(ctx, command)
	})
	err := (App{Config: c, Runner: runner}).Provision(ctx, false)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, pending) {
		t.Fatalf("provisioning skipped the cancellable vault-readiness gate: %v", err)
	}
}

// assertNoPersistedCredentials fails if any generated password was written to
// the installation directory.
func assertNoPersistedCredentials(t *testing.T, c Config, s databaseSecrets) {
	t.Helper()
	if err := filepath.WalkDir(c.workspace(), func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, password := range []string{s.Admin, s.Owner, s.ReadWrite} {
			if bytes.Contains(data, []byte(password)) {
				t.Fatalf("credential persisted in %s", path)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestManagedProvisionSecretTransportAndRegistryExclusion(t *testing.T) {
	for _, backend := range []DatabaseBackend{DatabaseFlexible} {
		for _, registry := range []bool{false, true} {
			t.Run(string(backend)+"/registry="+map[bool]string{true: "yes", false: "no"}[registry], func(t *testing.T) {
				c, _ := managedTestConfig(t, backend)
				// A non-default SKU shows the configured value, not the template default, is deployed.
				c.Database.SKU = DatabaseSKU{Name: "Standard_E4ds_v5", Tier: "MemoryOptimized"}
				replies := []reply{accountReply(c), targetReply()}
				if !registry {
					preflight := databasePreflightReplies(c)
					for i := range preflight {
						preflight[i].output = strings.ReplaceAll(strings.ReplaceAll(preflight[i].output,
							DefaultDatabaseSKU.Name, c.Database.SKU.Name), DefaultDatabaseSKU.Tier, c.Database.SKU.Tier)
					}
					replies = append(replies, preflight...)
				}
				replies = append(replies, reply{contains: "group exists", output: "false"})
				if !registry {
					replies = append(replies, reply{contains: c.deploymentName() + "-vault"},
						reply{contains: "deployment sub list", output: "[]"})
				}
				replies = append(replies, reply{contains: "deployment sub create"})
				r := databaseTestRunner(t, c, false, replies...)
				if err := (App{Config: c, Runner: r}).provision(t.Context(), false, registry); err != nil {
					t.Fatal(err)
				}
				last := r.calls[len(r.calls)-1]
				// The deployment never carries a password, so its errors stay visible.
				if last.SensitiveOutput {
					t.Fatal("provisioning hides Azure's deployment errors")
				}
				for _, call := range r.calls {
					if !strings.Contains(strings.Join(call.Args, " "), c.deploymentName()+"-vault") {
						continue
					}
					var vault struct {
						Parameters map[string]struct{ Value string }
					}
					if err := json.Unmarshal(call.Input, &vault); err != nil {
						t.Fatal(err)
					}
					// The upload identity has no path to database credentials.
					if vault.Parameters["operatorObjectId"].Value != c.AKS.Operator.ObjectID ||
						vault.Parameters["operatorPrincipalType"].Value != c.AKS.Operator.PrincipalType {
						t.Fatalf("database vault access was not granted to the AKS operator: %+v", vault.Parameters)
					}
					// The vault deployment also writes the group's tags, so it must record the SKU too.
					if vault.Parameters["databaseSkuName"].Value != c.Database.SKU.Name || vault.Parameters["databaseSkuTier"].Value != c.Database.SKU.Tier {
						t.Fatalf("database vault deployment dropped the SKU tag: %+v", vault.Parameters)
					}
				}
				path := filepath.Join(c.workspace(), "infra", "parameters.json")
				deployed, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var main struct {
					Parameters map[string]struct{ Value any }
				}
				if err := json.Unmarshal(deployed, &main); err != nil {
					t.Fatal(err)
				}
				if main.Parameters["databaseSkuName"].Value != c.Database.SKU.Name || main.Parameters["databaseSkuTier"].Value != c.Database.SKU.Tier {
					t.Fatalf("deployment did not receive the configured database SKU: %+v", main.Parameters)
				}
				if !registry {
					s, err := decodeDatabaseSecrets(c, r.secret)
					if err != nil {
						t.Fatal(err)
					}
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Contains(data, []byte(c.databaseVaultID())) || !bytes.Contains(data, []byte(`"reference"`)) {
						t.Fatal("ARM did not receive a Key Vault reference")
					}
					for _, password := range []string{s.Admin, s.Owner, s.ReadWrite} {
						if bytes.Contains(data, []byte(password)) || strings.Contains(strings.Join(last.Args, " "), password) {
							t.Fatal("password leaked into a local parameter file or argv")
						}
					}
					assertNoPersistedCredentials(t, c, s)
				} else {
					for _, call := range r.calls {
						if strings.Contains(strings.Join(call.Args, " "), "keyvault") {
							t.Fatalf("registry bootstrap accessed database credentials: %v", call.Args)
						}
					}
				}
			})
		}
	}
}

func TestManagedProvisionEnforcesDatabaseImmutability(t *testing.T) {
	for _, backend := range []DatabaseBackend{DatabaseFlexible} {
		resized := DatabaseSKU{Name: "Standard_D4ads_v5", Tier: "GeneralPurpose"}
		for _, tc := range []struct {
			name, recordedBackend, recordedRegion, recordedSKU, recordedTier string
			sku                                                              DatabaseSKU
			reject                                                           bool
		}{
			{name: "matching managed retry", recordedBackend: string(backend)},
			{name: "matching chosen SKU", recordedBackend: string(backend), sku: resized},
			{name: "untagged bundled group", reject: true},
			{name: "backend change", recordedBackend: string(DatabaseBundled), reject: true},
			{name: "region change", recordedBackend: string(backend), recordedRegion: "anotherregion", reject: true},
			{name: "missing managed region", recordedBackend: string(backend), recordedRegion: "-", reject: true},
			{name: "SKU change", recordedBackend: string(backend), recordedSKU: DefaultDatabaseSKU.Name, sku: resized, reject: true},
			{name: "tier change", recordedBackend: string(backend), recordedTier: "Burstable", reject: true},
			// Groups from builds before the SKU tag could only have the default SKU.
			{name: "untagged default SKU", recordedBackend: string(backend), recordedSKU: "-"},
			{name: "untagged group resized", recordedBackend: string(backend), recordedSKU: "-", sku: resized, reject: true},
		} {
			t.Run(string(backend)+"/"+tc.name, func(t *testing.T) {
				c, _ := managedTestConfig(t, backend)
				c.Database.SKU = tc.sku
				region := tc.recordedRegion
				if region == "" {
					region = c.DatabaseLocation()
				} else if region == "-" {
					region = ""
				}
				tags := map[string]string{
					ownershipTag: c.Installation.ID, "substrate-aks-database": tc.recordedBackend,
					"substrate-aks-database-location": region, "substrate-aks-database-sku": tc.recordedSKU,
					"substrate-aks-database-sku-tier": tc.recordedTier,
				}
				if tc.recordedTier == "" {
					tags["substrate-aks-database-sku-tier"] = c.Database.ComputeSKU().Tier
				}
				switch tc.recordedSKU {
				case "":
					tags["substrate-aks-database-sku"] = c.Database.ComputeSKU().Name
				case "-":
					delete(tags, "substrate-aks-database-sku")
					delete(tags, "substrate-aks-database-sku-tier")
				}
				group, err := json.Marshal(object{"location": c.Azure.Location, "tags": tags})
				if err != nil {
					t.Fatal(err)
				}
				preflight := databasePreflightReplies(c)
				for i := range preflight {
					preflight[i].output = strings.ReplaceAll(preflight[i].output, DefaultDatabaseSKU.Name, c.Database.ComputeSKU().Name)
				}
				replies := append([]reply{accountReply(c), targetReply()}, preflight...)
				replies = append(replies, reply{contains: "group exists", output: "true"}, reply{contains: "group show", output: string(group)})
				if !tc.reject {
					replies = append(replies, reply{contains: "aks list", output: "[]"}, vaultAbsentReply(c))
					replies = append(replies, reply{contains: "deployment sub what-if", output: `{"status":"Succeeded","changes":[]}`})
				}
				r := script(t, replies...)
				err = (App{Config: c, Runner: r}).Provision(t.Context(), true)
				if tc.reject {
					if err == nil || !strings.Contains(err.Error(), "switching") {
						t.Fatalf("database change did not stop before deployment: %v", err)
					}
				} else if err != nil {
					t.Fatalf("matching managed retry was rejected: %v", err)
				}
			})
		}
	}
}

// vaultReply answers the database vault read with output or err.
func vaultReply(c Config, output string, err error) reply {
	return reply{contains: "resource show --ids " + c.databaseVaultID() + " --query id", output: output, err: err}
}

// azError mimics how ExecRunner reports an az failure with its stderr tail.
func azError(code, message string) error {
	return fmt.Errorf("az failed: exit status 3\nERROR: (%s) %s\nCode: %s\nMessage: %s", code, message, code, message)
}

func vaultAbsentReply(c Config) reply {
	return vaultReply(c, "", azError("ResourceNotFound", "The Resource 'Microsoft.KeyVault/vaults/"+c.databaseVaultName()+"' under resource group '"+c.Azure.ResourceGroup+"' was not found."))
}

func TestManagedProvisionBindsTheVaultOperatorBeforeAKS(t *testing.T) {
	const operator, other = "44444444-4444-4444-8444-444444444444", "55555555-5555-4555-8555-555555555555"
	unreadable := azError("AuthorizationFailed", "The client does not have authorization to perform this action.")
	vaultError := func(err error) func(Config) reply {
		return func(c Config) reply { return vaultReply(c, "", err) }
	}
	for _, tc := range []struct {
		name     string
		vault    func(Config) reply
		officers *reply
		reject   string
	}{
		// A failed first run granted the vault to another operator before AKS existed.
		{name: "another operator", officers: &reply{output: `["` + strings.ToUpper(operator) + `","` + other + `"]`},
			reject: "require a separately reviewed migration. Principal " + other + " holds Key Vault Secrets Officer"},
		// The documented recovery after a vault-only run: retry as aks.operator, with no added grant.
		{name: "same operator", officers: &reply{output: `["` + strings.ToUpper(operator) + `"]`}},
		// Only a missing vault is a first run; other read failures refuse.
		{name: "no vault", vault: vaultAbsentReply},
		{name: "unreadable vault", vault: vaultError(unreadable), reject: "check that you can read the vault and its role assignments"},
		{name: "missing resource group", vault: vaultError(azError("ResourceGroupNotFound", "Resource group 'substrate-test' could not be found.")),
			reject: "check that you can read the vault and its role assignments"},
		{name: "unreadable assignments", officers: &reply{err: unreadable}, reject: "check that you can read the vault and its role assignments"},
		// The vault deployment never granted the first operator, so a corrected one may proceed.
		{name: "grant never landed", officers: &reply{output: "[]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := managedTestConfig(t, DatabaseFlexible)
			group, err := json.Marshal(object{"location": c.Azure.Location, "tags": map[string]string{
				ownershipTag: c.Installation.ID, "substrate-aks-database": string(DatabaseFlexible),
				"substrate-aks-database-location": c.DatabaseLocation(), "substrate-aks-database-sku": DefaultDatabaseSKU.Name,
				"substrate-aks-database-sku-tier": DefaultDatabaseSKU.Tier,
			}})
			if err != nil {
				t.Fatal(err)
			}
			var vault reply
			if tc.officers != nil {
				vault = vaultReply(c, `"`+c.databaseVaultID()+`"`, nil)
			} else {
				vault = tc.vault(c)
			}
			replies := append([]reply{accountReply(c), targetReply()}, databasePreflightReplies(c)...)
			replies = append(replies, reply{contains: "group exists", output: "true"}, reply{contains: "group show", output: string(group)},
				reply{contains: "aks list", output: "[]"}, vault)
			if tc.officers != nil {
				officers := *tc.officers
				officers.contains = "role assignment list --scope " + c.databaseVaultID() + " --role b86a8fe4-44ce-4948-aee5-eccb2c155cd7 --query [].principalId --fill-principal-name false --fill-role-definition-name false"
				replies = append(replies, officers)
			}
			if tc.reject == "" {
				replies = append(replies, reply{contains: "deployment sub create --name " + c.deploymentName() + "-vault", err: errors.New("vault reached")})
			}
			r := script(t, replies...)
			err = (App{Config: c, Runner: r}).Provision(t.Context(), false)
			if tc.reject != "" {
				if err == nil || !strings.Contains(err.Error(), tc.reject) {
					t.Fatalf("the vault grant was not refused: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "vault reached") {
				t.Fatalf("the vault was not reconciled for the configured operator: %v", err)
			}
		})
	}
}

func TestManagedPreviewDoesNotPersistCredentials(t *testing.T) {
	c, _ := managedTestConfig(t, DatabaseFlexible)
	r := script(t, accountReply(c), targetReply(), databaseRegionReply(c.Database.Backend), reply{contains: "group exists", output: "false"},
		reply{contains: "deployment sub what-if", output: `{"status":"Succeeded","changes":[]}`})
	if err := (App{Config: c, Runner: r}).Provision(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(c.workspace(), "infra/parameters.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preview retained a credential-bearing parameter file")
	}
	last := r.calls[len(r.calls)-1]
	if last.SensitiveOutput || !strings.Contains(strings.Join(last.Args, " "), "--parameters @/dev/stdin") ||
		!bytes.Contains(last.Input, []byte("PreviewOnly-NotARealPassword1!")) {
		t.Fatal("preview must use public placeholder input and retain Azure diagnostics")
	}
}

func TestManagedUpstreamUsesExplicitSecretEnvironment(t *testing.T) {
	for _, tc := range []struct {
		backend   DatabaseBackend
		component string
	}{
		{DatabaseFlexible, "ate-system"}, {DatabaseFlexible, "apiserver"},
	} {
		t.Run(string(tc.backend)+"/"+tc.component, func(t *testing.T) {
			component := tc.component
			c, db := managedTestConfig(t, tc.backend)
			r := databaseTestRunner(t, c, true)
			a := App{Config: c, Runner: r}
			s, err := a.databaseCredentials(t.Context(), false)
			if err != nil {
				t.Fatal(err)
			}
			env, err := a.databaseEnvironment(t.Context(), db)
			if err != nil {
				t.Fatal(err)
			}
			r.replies = append(r.replies, reply{contains: "go run ./cmd/ate-setup deploy " + component})
			if err := a.upstream(t.Context(), t.TempDir(), env, "deploy", component); err != nil {
				t.Fatal(err)
			}
			cmd := r.calls[len(r.calls)-1]
			if cmd.SensitiveOutput || !strings.Contains(strings.Join(cmd.Env, "\n"), "ATE_API_POSTGRES_OWNER_CONNECTION_STRING=") ||
				!strings.Contains(strings.Join(cmd.Env, "\n"), "sslmode=verify-full") {
				t.Fatal("upstream lost external database settings, or hides rollout failures")
			}
			// Rollout output is logged, so both DSNs and their passwords must be redacted.
			for _, entry := range cmd.Env {
				if key, value, _ := strings.Cut(entry, "="); strings.HasSuffix(key, "_CONNECTION_STRING") && !slices.Contains(cmd.Redact, value) {
					t.Fatalf("upstream does not redact %s", key)
				}
			}
			for _, password := range []string{s.Owner, s.ReadWrite} {
				if !slices.Contains(cmd.Redact, password) || !slices.Contains(cmd.Redact, url.QueryEscape(password)) {
					t.Fatal("upstream does not redact a database password")
				}
			}
			for _, secret := range []string{s.Admin, s.Owner, s.ReadWrite} {
				if strings.Contains(strings.Join(cmd.Args, " "), secret) {
					t.Fatal("credential leaked into argv")
				}
			}
			for _, identity := range []struct{ key, login, password string }{
				{"ATE_API_POSTGRES_OWNER_CONNECTION_STRING=", "substrate_owner_user", s.Owner},
				{"ATE_API_POSTGRES_READ_WRITE_CONNECTION_STRING=", "substrate_readwrite_user", s.ReadWrite},
			} {
				found := false
				for _, entry := range cmd.Env {
					if value, ok := strings.CutPrefix(entry, identity.key); ok {
						dsn, err := url.Parse(value)
						if err != nil || dsn.User == nil {
							t.Fatal("invalid external DSN")
						}
						password, _ := dsn.User.Password()
						if dsn.User.Username() != identity.login || password != identity.password ||
							dsn.Hostname() != db.Host || dsn.Path != "/substrate" {
							t.Fatal("upstream received the wrong database login or endpoint")
						}
						found = true
					}
				}
				if !found {
					t.Fatal("upstream did not receive both database identities")
				}
			}
		})
	}
}

// noVaultRunner fails on any Key Vault command.
type noVaultRunner struct {
	t *testing.T
	Runner
}

func (r noVaultRunner) Run(ctx context.Context, c Command) ([]byte, error) {
	if len(c.Args) > 1 && c.Args[0] == "az" && c.Args[1] == "keyvault" {
		r.t.Fatalf("Key Vault command without a database consumer: %v", c.Args)
	}
	return r.Runner.Run(ctx, c)
}

func TestOnlyDatabaseConsumersReadCredentials(t *testing.T) {
	sandbox := []byte("sandbox")
	for _, component := range []string{"atelet", "ate-system", "apiserver"} {
		t.Run("install "+component, func(t *testing.T) {
			c, db := managedTestConfig(t, DatabaseFlexible)
			i := testInfrastructure()
			i.Database = db
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "pkg/postgressetup"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "pkg/postgressetup/setup.sql"), []byte("SELECT 1;"), 0600); err != nil {
				t.Fatal(err)
			}
			var bootstrap []reply
			if component != "atelet" {
				bootstrap = []reply{{contains: "apply -f -"}, {contains: "delete job/"}, {contains: "create -f -"},
					{contains: "apply -f -"}, {contains: "get job substrate-aks-postgres-bootstrap",
						output: `{"status":{"conditions":[{"type":"Complete","status":"True"}]}}`}, {contains: "delete job/"}}
			}
			vault := databaseTestRunner(t, c, true, append(bootstrap, reply{contains: "apply -f -"},
				reply{contains: "go run ./cmd/ate-setup deploy " + component}, reply{contains: "apply -f -"},
				reply{contains: "apply -f -"})...)
			var r Runner = vault
			if component == "atelet" {
				r = noVaultRunner{t, vault}
			}
			if err := (App{Config: c, Runner: r}).deploy(t.Context(), root, "fp", component, i, sandbox); err != nil {
				t.Fatal(err)
			}
			checkpoint, deploy := -1, -1
			for n, call := range vault.calls {
				if checkpoint < 0 && bytes.Contains(call.Input, []byte(`"installing:`+component+`"`)) {
					checkpoint = n
				}
				if strings.Contains(strings.Join(call.Args, " "), "ate-setup deploy") {
					deploy = n
				}
				if call.Args[0] == "az" && call.Args[1] == "keyvault" && checkpoint >= 0 {
					t.Fatal("Key Vault is read after the install checkpoint, so its failure blocks demo and client")
				}
			}
			if checkpoint < 0 || deploy < 0 {
				t.Fatal("install did not checkpoint and deploy")
			}
			got := strings.Contains(strings.Join(vault.calls[deploy].Env, "\n"), "ATE_API_POSTGRES_OWNER_CONNECTION_STRING=")
			if got != (component != "atelet") {
				t.Fatalf("%s received database settings: %t", component, got)
			}
		})
	}
	t.Run("demo", func(t *testing.T) {
		c, db := managedTestConfig(t, DatabaseFlexible)
		i := testInfrastructure()
		i.Database = db
		outputs, err := json.Marshal(i)
		if err != nil {
			t.Fatal(err)
		}
		fp := fingerprint(c, i)
		// A cached managed checkout lets demo skip fetching source.
		root := filepath.Join(c.workspace(), "source-"+fp+"-v2")
		if err := os.MkdirAll(root, 0700); err != nil {
			t.Fatal(err)
		}
		p := prepared{Fingerprint: fp, Files: map[string]string{}}
		for _, name := range []string{"atelet.yaml", "api.yaml", "postgres.yaml", "otel.yaml", "base.yaml", "demo.yaml"} {
			if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0600); err != nil {
				t.Fatal(err)
			}
			p.Files[name] = checksum([]byte(name))
		}
		marker, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".substrate-aks-prepared.json"), marker, 0600); err != nil {
			t.Fatal(err)
		}
		record := `{"data":{"installationId":"` + c.Installation.ID + `","fingerprint":"` + fp + `","phase":"deployed"}}`
		s := script(t, reply{contains: "group exists", output: "true"}, ownerReply(c),
			reply{contains: "deployment sub list", output: string(outputs)}, reply{contains: "aks get-credentials"},
			reply{contains: "kubelogin convert-kubeconfig", effect: func(cmd Command) {
				if err := os.WriteFile(cmd.Args[len(cmd.Args)-1], entraKubeconfigFixture(c.AKS.ClusterName), 0600); err != nil {
					t.Fatal(err)
				}
			}},
			reply{contains: "get namespace ate-system", output: "{}"}, reply{contains: "get configmap substrate-aks-install", output: record},
			reply{contains: "git rev-parse HEAD", output: c.Substrate.Source.Commit}, reply{contains: "git diff --name-only HEAD"},
			reply{contains: "git ls-files --others -z --", output: ".substrate-aks-prepared.json\x00"},
			reply{contains: "go run ./cmd/ate-setup deploy demo counter-microvm"})
		if err := (App{Config: c, Runner: noVaultRunner{t, s}}).Demo(t.Context()); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.Join(s.calls[len(s.calls)-1].Env, "\n"), "ATE_API_POSTGRES") {
			t.Fatal("demo received database settings")
		}
	})
}

func TestDatabaseBootstrapFailureCleansSecretsAndDoesNotSucceed(t *testing.T) {
	c, db := managedTestConfig(t, DatabaseFlexible)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "pkg/postgressetup"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg/postgressetup/setup.sql"), []byte("SELECT 1;"), 0600); err != nil {
		t.Fatal(err)
	}
	r := databaseTestRunner(t, c, true, reply{contains: "apply -f -"}, reply{contains: "delete job/"},
		reply{contains: "create -f -"}, reply{contains: "apply -f -"},
		reply{contains: "get job substrate-aks-postgres-bootstrap",
			output: `{"status":{"conditions":[{"type":"Failed","status":"True","reason":"BackoffLimitExceeded"}]}}`},
		reply{contains: "describe job"},
		reply{contains: "delete job/"})
	a := App{Config: c, Runner: r}
	if err := a.bootstrapDatabase(t.Context(), root, db); err == nil || !strings.Contains(err.Error(), "BackoffLimitExceeded") {
		t.Fatalf("bootstrap failure was hidden: %v", err)
	}
	secretCall := r.calls[4]
	// create leaves no last-applied annotation holding a second plaintext copy.
	if !slices.Contains(secretCall.Args, "create") || !bytes.Contains(secretCall.Input, []byte("PGPASSWORD")) {
		t.Fatalf("bootstrap secret is not created from stdin: %v", secretCall.Args)
	}
	s, err := a.databaseCredentials(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, password := range []string{s.Admin, s.Owner, s.ReadWrite} {
		if !slices.Contains(secretCall.Redact, password) {
			t.Fatal("bootstrap secret command does not redact a password")
		}
	}
	for _, cmd := range r.calls {
		if strings.Contains(strings.Join(cmd.Args, " "), "logs") {
			t.Fatal("bootstrap retrieved potentially secret-bearing SQL logs")
		}
	}
}

type diagnosticDeadlineRunner struct {
	Runner
	described bool
	deadline  time.Time
}

func (r *diagnosticDeadlineRunner) Run(ctx context.Context, c Command) ([]byte, error) {
	if slices.Contains(c.Args, "describe") {
		r.described = true
		r.deadline, _ = ctx.Deadline()
	}
	return r.Runner.Run(ctx, c)
}

func TestDatabaseBootstrapDiagnosticDoesNotDelayCleanup(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(map[bool]string{false: "bounded", true: "skipped after cancellation"}[cancelled], func(t *testing.T) {
			c, db := managedTestConfig(t, DatabaseFlexible)
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "pkg/postgressetup"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "pkg/postgressetup/setup.sql"), []byte("SELECT 1;"), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			status := reply{contains: "get job substrate-aks-postgres-bootstrap",
				output: `{"status":{"conditions":[{"type":"Failed","status":"True","reason":"BackoffLimitExceeded"}]}}`}
			replies := []reply{{contains: "apply -f -"}, {contains: "delete job/"}, {contains: "create -f -"}, {contains: "apply -f -"}, status}
			if cancelled {
				replies[4].effect = func(Command) { cancel() }
			} else {
				replies = append(replies, reply{contains: "describe job"})
			}
			r := &diagnosticDeadlineRunner{Runner: databaseTestRunner(t, c, true, append(replies, reply{contains: "delete job/"})...)}
			start := time.Now()
			if err := (App{Config: c, Runner: r}).bootstrapDatabase(ctx, root, db); err == nil {
				t.Fatal("bootstrap failure was hidden")
			}
			if r.described == cancelled || !cancelled && (r.deadline.IsZero() || r.deadline.Sub(start) > time.Minute) {
				t.Fatalf("diagnostic ran %v with deadline %v; it must be bounded and skipped once the caller cancels", r.described, r.deadline)
			}
		})
	}
}

func TestDatabaseBootstrapWaitObservesTerminalConditions(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		responses  []string
	}{
		{"complete after pending", "", []string{`{"status":{}}`,
			`{"status":{"conditions":[{"type":"Complete","status":"True"}]}}`}},
		{"failed immediately", "BackoffLimitExceeded", []string{
			`{"status":{"conditions":[{"type":"Failed","status":"True","reason":"BackoffLimitExceeded"}]}}`}},
		{"only true conditions are terminal", "DeadlineExceeded", []string{
			`{"status":{"conditions":[{"type":"Failed","status":"False"},{"type":"Complete","status":"False"}]}}`,
			`{"status":{"conditions":[{"type":"Failed","status":"True","reason":"DeadlineExceeded"}]}}`}},
		{"malformed response", "invalid database bootstrap Job status", []string{"{"}},
		{"null response", "invalid database bootstrap Job status", []string{"null"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replies := make([]reply, len(tc.responses))
			for i, response := range tc.responses {
				replies[i] = reply{contains: "get job substrate-aks-postgres-bootstrap --namespace=ate-system --output=json", output: response}
			}
			r := script(t, replies...)
			c, _ := managedTestConfig(t, DatabaseFlexible)
			err := (App{Config: c, Runner: r}).waitDatabaseBootstrap(t.Context(), 0, time.Minute)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("wanted %q, got %v", tc.want, err)
			}
		})
	}
}

func TestDatabaseBootstrapWaitPropagatesQueryFailure(t *testing.T) {
	c, _ := managedTestConfig(t, DatabaseFlexible)
	failed := errors.New("Kubernetes API unavailable")
	r := script(t, reply{contains: "get job", err: failed})
	if err := (App{Config: c, Runner: r}).waitDatabaseBootstrap(t.Context(), time.Hour, time.Minute); !errors.Is(err, failed) {
		t.Fatalf("query failure was lost or retried: %v", err)
	}
}

func TestDatabaseBootstrapWaitCancellationAndDeadline(t *testing.T) {
	for _, scenario := range []string{"canceled", "deadline during query", "deadline between queries"} {
		t.Run(scenario, func(t *testing.T) {
			c, _ := managedTestConfig(t, DatabaseFlexible)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := context.DeadlineExceeded
			calls := 0
			r := databaseRunnerFunc(func(queryCtx context.Context, _ Command) ([]byte, error) {
				calls++
				switch scenario {
				case "canceled":
					cancel()
				case "deadline during query":
					<-queryCtx.Done()
					return nil, queryCtx.Err()
				}
				return []byte(`{"status":{}}`), nil
			})
			if scenario == "canceled" {
				want = context.Canceled
			}
			timeout := time.Millisecond
			if scenario == "canceled" {
				timeout = time.Minute
			}
			err := (App{Config: c, Runner: r}).waitDatabaseBootstrap(ctx, time.Hour, timeout)
			if !errors.Is(err, want) || calls != 1 {
				t.Fatalf("wait did not stop on %v after one query: calls=%d, err=%v", want, calls, err)
			}
		})
	}
}

package auth

import (
	"context"
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// StaticStore serves keys from a YAML file. It is meant for development and for
// running the gateway without the control plane.
//
//	keys:
//	  - key: sk-sluice-dev-local          # or hash: <sha256 hex>
//	    tenant: demo
//	    rpm: 60
//	    allowed_models: [smart]
type StaticStore struct {
	keys map[string]*Key
}

type staticFile struct {
	Keys []struct {
		Key           string   `yaml:"key"`
		Hash          string   `yaml:"hash"`
		ID            string   `yaml:"id"`
		Tenant        string   `yaml:"tenant"`
		Name          string   `yaml:"name"`
		RPM           int      `yaml:"rpm"`
		TPM           int      `yaml:"tpm"`
		MonthlyBudget float64  `yaml:"monthly_budget_usd"`
		AllowedModels []string `yaml:"allowed_models"`
		RedactPII     bool     `yaml:"redact_pii"`
		Disabled      bool     `yaml:"disabled"`
	} `yaml:"keys"`
}

// LoadStatic reads a keys file.
func LoadStatic(path string) (*StaticStore, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read keys file: %w", err)
	}
	var f staticFile
	if err := yaml.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("parse keys file: %w", err)
	}
	s := &StaticStore{keys: map[string]*Key{}}
	for i, k := range f.Keys {
		hash := k.Hash
		if hash == "" {
			if k.Key == "" {
				return nil, fmt.Errorf("keys file entry %d: key or hash is required", i)
			}
			hash = Hash(k.Key)
		}
		id := k.ID
		if id == "" {
			id = hash[:12]
		}
		tenant := k.Tenant
		if tenant == "" {
			tenant = "default"
		}
		s.keys[hash] = &Key{
			ID: id, TenantID: tenant, Name: k.Name, RPM: k.RPM, TPM: k.TPM,
			MonthlyBudgetMicros: int64(k.MonthlyBudget * 1e6), AllowedModels: k.AllowedModels,
			RedactPII: k.RedactPII, Disabled: k.Disabled,
		}
	}
	return s, nil
}

// Lookup implements Store.
func (s *StaticStore) Lookup(_ context.Context, hash string) (*Key, error) {
	if k, ok := s.keys[hash]; ok {
		return k, nil
	}
	return nil, ErrNotFound
}

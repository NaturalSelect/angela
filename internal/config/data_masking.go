package config

type DataMaskingMode uint8

const (
	MaskingInherit DataMaskingMode = iota
	MaskingOn
	MaskingOff
)

func (m DataMaskingMode) Next() DataMaskingMode { return (m + 1) % 3 }

func (m DataMaskingMode) String() string {
	return [...]string{"Inherit", "Force on", "Force off"}[m]
}

type DataMaskingPolicy struct {
	Mode DataMaskingMode
	flag *bool
	cfg  *Config
}

func (s *ConfigStore) DataMaskingPolicy() DataMaskingPolicy {
	_, policy := s.ModelSnapshot()
	return policy
}

func (s *ConfigStore) ModelSnapshot() (*Config, DataMaskingPolicy) {
	s.configMu.RLock()
	defer s.configMu.RUnlock()
	return s.config, DataMaskingPolicy{Mode: s.maskingMode, flag: s.overrides.DataMasking, cfg: s.config}
}

func (s *ConfigStore) CycleDataMasking() DataMaskingMode {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.maskingMode = s.maskingMode.Next()
	return s.maskingMode
}

func (p DataMaskingPolicy) EnabledFor(sel SelectedModel) bool {
	if p.Mode != MaskingInherit {
		return p.Mode == MaskingOn
	}
	if p.flag != nil {
		return *p.flag
	}
	if p.cfg == nil {
		return false
	}
	if m := p.cfg.GetModel(sel.Provider, sel.Model); m != nil && m.DataMasking != nil {
		return *m.DataMasking
	}
	if provider, ok := p.cfg.Providers.Get(sel.Provider); ok && provider.DataMasking != nil {
		return *provider.DataMasking
	}
	return p.cfg.Options != nil && p.cfg.Options.DataMasking != nil && *p.cfg.Options.DataMasking
}

package config

import (
	"fmt"
	"io"
	"os"

	"gopkg.in/yaml.v3"
)

type LLMModel struct {
	Name     string `yaml:"name"`
	ModelId  string `yaml:"model_id"`
	Provider string `yaml:"provider"`
}

type MemoryThresholds struct {
	FactConfidenceMin       float64 `yaml:"fact_confidence_min"`
	PreferenceConfidenceMin float64 `yaml:"preference_confidence_min"`
	SemanticDedupCosine     float64 `yaml:"semantic_dedup_cosine"`
}

type MemoryRetrieval struct {
	FactsTopK    int `yaml:"facts_top_k"`
	EpisodesTopK int `yaml:"episodes_top_k"`
	// CompactionLowWaterTokens is the target size (in tokens) WindowCompactor evicts
	// the live trace-replay window down to once a compaction pass runs.
	CompactionLowWaterTokens int `yaml:"compaction_low_water_tokens"`
	// CompactionHighWaterTokens is the token threshold that triggers a compaction
	// pass — measured from the real InputTokens the provider reports for the turn
	// that just ran, not an estimate. Waiting for a high-water mark well above
	// CompactionLowWaterTokens (instead of evicting continuously) is what keeps the
	// replayed prefix stable for most turns, which a prefix-based provider cache
	// needs to actually help.
	CompactionHighWaterTokens int `yaml:"compaction_high_water_tokens"`
	// ScheduledCompactionTargetTokens is the live-window size a scheduled (recurring)
	// action compacts down to right before it runs. Its prompt cache is always cold by
	// then, so a small target is pure savings. Negative disables pre-run compaction.
	ScheduledCompactionTargetTokens int `yaml:"scheduled_compaction_target_tokens"`
}

type MemoryEpisode struct {
	MinTurns int `yaml:"min_turns"`
}

type MemoryConfig struct {
	Embedding struct {
		Model string `yaml:"model"`
	} `yaml:"embedding"`
	Extractor struct {
		Model string `yaml:"model"`
	} `yaml:"extractor"`
	Thresholds MemoryThresholds `yaml:"thresholds"`
	Retrieval  MemoryRetrieval  `yaml:"retrieval"`
	Episode    MemoryEpisode    `yaml:"episode"`
}

type Config struct {
	MaxConcurrentRequests int          `yaml:"max_concurrent_requests"`
	DefaultModel          LLMModel     `yaml:"default_model"`
	Models                []LLMModel   `yaml:"models"`
	Memory                MemoryConfig `yaml:"memory"`
}

func LoadConfig() (*Config, error) {
	file, err := os.Open("config/application.yaml")
	if err != nil {
		fmt.Printf("Error opening file: %v\n", err)
		return nil, err
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		fmt.Printf("Error reading file: %v\n", err)
		return nil, err
	}
	var config Config
	err = yaml.Unmarshal(data, &config)
	if err != nil {
		fmt.Printf("Error parsing YAML: %v\n", err)
		return nil, err
	}

	applyMemoryDefaults(&config.Memory)
	return &config, nil
}

func applyMemoryDefaults(m *MemoryConfig) {
	if m.Embedding.Model == "" {
		m.Embedding.Model = "text-embedding-3-small"
	}
	if m.Extractor.Model == "" {
		m.Extractor.Model = "gpt-6-luna"
	}
	if m.Thresholds.FactConfidenceMin == 0 {
		m.Thresholds.FactConfidenceMin = 0.7
	}
	if m.Thresholds.PreferenceConfidenceMin == 0 {
		m.Thresholds.PreferenceConfidenceMin = 0.8
	}
	if m.Thresholds.SemanticDedupCosine == 0 {
		m.Thresholds.SemanticDedupCosine = 0.92
	}
	if m.Retrieval.FactsTopK == 0 {
		m.Retrieval.FactsTopK = 5
	}
	if m.Retrieval.EpisodesTopK == 0 {
		m.Retrieval.EpisodesTopK = 2
	}
	if m.Retrieval.CompactionLowWaterTokens == 0 {
		m.Retrieval.CompactionLowWaterTokens = 3000
	}
	if m.Retrieval.CompactionHighWaterTokens == 0 {
		m.Retrieval.CompactionHighWaterTokens = 6000
	}
	if m.Retrieval.ScheduledCompactionTargetTokens == 0 {
		m.Retrieval.ScheduledCompactionTargetTokens = 1000
	}
	if m.Episode.MinTurns == 0 {
		m.Episode.MinTurns = 3
	}
}

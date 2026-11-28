package model

import (
	"fmt"
	"slices"
	"strings"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/ui/common"
)

// variantStackInfo names the stack in the order it applies. A lone
// reasoning level is left out because the reasoning line already shows it.
func variantStackInfo(model config.ProviderModel, stack config.VariantStack) string {
	switch {
	case len(stack) == 0:
		return ""
	case len(stack) == 1 && slices.Contains(model.ReasoningLevels, stack[0]):
		return ""
	case len(stack) == 1:
		return "Variant " + stack[0]
	}
	return "Variants " + strings.Join(stack, " → ")
}

// modelInfo renders the current model information including reasoning
// settings and context usage/cost.
func (m *UI) modelInfo(width int) string {
	active := m.activeAgent()
	reasoningInfo := ""
	variantInfo := ""
	providerName := ""

	if active != nil {
		variantInfo = variantStackInfo(active.CatwalkCfg, active.Variants)
		// Get provider name first
		providerConfig, ok := m.com.Config().Providers.Get(active.ModelCfg.Provider)
		if ok {
			providerName = providerConfig.Name

			// ModelCfg already has the session's preset folded in, so
			// what is rendered here is what the turn actually runs on.
			if active.CatwalkCfg.CanReason {
				if len(active.CatwalkCfg.ReasoningLevels) == 0 {
					if active.Think {
						reasoningInfo = "Thinking On"
					} else {
						reasoningInfo = "Thinking Off"
					}
				} else {
					reasoningInfo = fmt.Sprintf("Reasoning %s", common.FormatReasoningEffort(active.CatwalkCfg.DefaultReasoningEffort))
				}
			}
		}
	}

	var modelContext *common.ModelContextInfo
	if active != nil && m.session != nil {
		modelContext = &common.ModelContextInfo{
			ContextUsed:    m.session.CompletionTokens + m.session.PromptTokens,
			Cost:           m.session.Cost,
			ModelContext:   active.CatwalkCfg.ContextWindow,
			EstimatedUsage: m.session.EstimatedUsage,
		}
	}
	var modelName string
	if active != nil {
		modelName = active.CatwalkCfg.Name
	}
	return common.ModelInfo(m.com.Styles, modelName, providerName, reasoningInfo, variantInfo, modelContext, width)
}

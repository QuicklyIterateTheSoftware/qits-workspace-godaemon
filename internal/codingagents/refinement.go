package codingagents

import (
	"fmt"
	"maps"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

const refinementTimeout = 120 * time.Second

const refinementMetaPrompt = `You rewrite raw speech-to-text transcripts into prompts for an autonomous coding agent.

The transcript below was dictated by a developer describing work to do in a workspace.
Workspace branch: %s
Workspace goal (preamble):
%s

Rewrite the transcript into a clear, imperative task prompt for the coding agent:
- Fix speech-recognition artifacts: misheard words, missing punctuation, filler words,
  false starts and self-corrections (keep only the corrected intent).
- Preserve every technical detail (names, paths, constraints). Do not invent requirements
  or add steps the speaker did not ask for.
- Structure: one summary sentence of the goal, then bullet points for specifics if any.
- Output ONLY the rewritten prompt text - no commentary, no headings, no code fences.

Transcript:
%s
`

// PromptRefinementService rewrites raw speech-to-text transcripts into task prompts
// by running the default coding agent non-interactively and returning stdout.
type PromptRefinementService struct {
	processes     ProcessRunner
	checkout      commands.CheckoutContext
	defaults      AgentDefaults
	claudeMount   string
	workspaceRoot string
}

// NewPromptRefinementService creates a PromptRefinementService.
func NewPromptRefinementService(
	processes ProcessRunner,
	checkout commands.CheckoutContext,
	defaults AgentDefaults,
	claudeMount, workspaceRoot string,
) *PromptRefinementService {
	return &PromptRefinementService{
		processes:     processes,
		checkout:      checkout,
		defaults:      defaults,
		claudeMount:   claudeMount,
		workspaceRoot: workspaceRoot,
	}
}

// Refine rewrites transcript into a clean imperative coding-agent prompt.
func (s *PromptRefinementService) Refine(transcript, preamble string) (string, error) {
	if strings.TrimSpace(transcript) == "" {
		return "", commands.NewInvalidCommandRequestError("transcript is required")
	}
	agentType := AgentTypeClaude
	if s.defaults != nil {
		agentType = s.defaults.DefaultAgentType()
	}
	branch := ""
	if s.checkout != nil {
		branch = s.checkout.Branch()
	}
	if strings.TrimSpace(preamble) == "" {
		preamble = "(none)"
	}
	metaPrompt := fmt.Sprintf(refinementMetaPrompt, branch, preamble, transcript)

	agent, err := NewCodingAgent(agentType)
	if err != nil {
		return "", err
	}
	agent.PlainTextOutput()

	model := ""
	if s.defaults != nil {
		model = strings.TrimSpace(s.defaults.RefinementModel())
	}
	if model == "" && agentType == AgentTypeClaude {
		model = "haiku"
	}
	if model != "" {
		agent.Model(model)
	}
	spec, err := agent.Run(metaPrompt)
	if err != nil {
		return "", err
	}
	env := maps.Clone(spec.Environment)
	if env == nil {
		env = make(map[string]string)
	}
	if strings.TrimSpace(s.claudeMount) != "" && agentType == AgentTypeClaude {
		env["HOME"] = s.claudeMount
	}
	res, err := s.processes.Exec([]string{"bash", "-lc", spec.Script}, s.workspaceRoot, env, refinementTimeout)
	if err != nil {
		return "", fmt.Errorf("Prompt refinement failed: %w", err)
	}
	if res.TimedOut {
		return "", fmt.Errorf("Prompt refinement timed out after %ds", int(refinementTimeout.Seconds()))
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("Prompt refinement failed (exit %d): %s", res.ExitCode, tailText(res.Stderr, 500))
	}
	prompt := strings.TrimSpace(res.Stdout)
	if prompt == "" {
		return "", fmt.Errorf("Prompt refinement produced no output")
	}
	return prompt, nil
}

func tailText(text string, maxLen int) string {
	stripped := strings.TrimSpace(text)
	if len(stripped) <= maxLen {
		return stripped
	}
	return stripped[len(stripped)-maxLen:]
}

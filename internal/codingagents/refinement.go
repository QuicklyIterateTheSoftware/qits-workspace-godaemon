package codingagents

import (
	"fmt"
	"maps"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

const refinementTimeout = 120 * time.Second

// refinementDefaults are the fast model and its effort for a rewrite when none is configured. A
// harness that is not here uses its own default. Gemini Helium is Antigravity's fast model, and the
// one that every plan has.
var refinementDefaults = map[apigen.AgentType]struct{ model, effort string }{
	apigen.AgentTypeClaude: {model: "haiku"},
	apigen.AgentTypeAgy:    {model: "gemini-helium", effort: "low"},
}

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
	agentType := apigen.AgentTypeClaude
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
	effort := ""
	if model == "" {
		fast := refinementDefaults[agentType]
		model, effort = fast.model, fast.effort
	}
	if model != "" {
		agent.Model(model)
	}
	if effort != "" {
		agent.Effort(effort)
	}
	spec, err := agent.Run(metaPrompt)
	if err != nil {
		return "", err
	}
	env := maps.Clone(spec.Environment)
	if env == nil {
		env = make(map[string]string)
	}
	if strings.TrimSpace(s.claudeMount) != "" && UsesHomeMount(agentType) {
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
		// Its stderr stays out, as a shell and a harness quote the prompt.
		return "", fmt.Errorf("Prompt refinement failed (exit %d)", res.ExitCode)
	}
	prompt := strings.TrimSpace(res.Stdout)
	if prompt == "" {
		return "", fmt.Errorf("Prompt refinement produced no output")
	}
	return prompt, nil
}

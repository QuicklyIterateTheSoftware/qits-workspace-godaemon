package codingagents

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// Antigravity's first start on a credential volume asks for the colours and then for its terms (qits-5626). It keeps
// that it did so in cache/onboarding.json, and asks again while neither of the two keys below is true (agy 1.6.4).
// What was chosen for the data use is not there: agy sends it to the Google account, and nothing here touches it.
// It also asks whether it may trust the folder, which --settings answers at each launch.
const agyOnboarding = "cache/onboarding.json"

var agyOnboardingKeys = []string{"onboardingComplete", "consumerOnboardingComplete"}

// AgyTermsError is a start of Antigravity that would stand still at its first screens, as nobody watches the terminal.
type AgyTermsError struct{}

func (*AgyTermsError) Error() string {
	return "Antigravity asks for its terms at its first start on this node, and nobody watches this terminal. " +
		"Its owner answers once, in the terminal of an ad-hoc agent with Antigravity on this node, or accepts them for every node " +
		"with the toggle workspaces-agy-terms-accepted."
}

// agyFirstStart lets agy start without its first questions if the owner accepted the terms, and refuses the start if
// they did not and it would ask nobody.
func (s *AgentLaunchService) agyFirstStart(harness apigen.AgentType, accepted, nobodyThere bool) error {
	if harness != apigen.AgentTypeAgy || s.claudeMount == "" || !accepted && !nobodyThere {
		return nil
	}
	file := filepath.Join(configDirFor(s.claudeMount, apigen.AgentTypeAgy), agyOnboarding)
	state := map[string]any{}
	raw, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if json.Unmarshal(raw, &state) != nil || state == nil {
		state = map[string]any{} // agy starts anew on what it cannot read, too
	}
	for _, key := range agyOnboardingKeys {
		if state[key] == true {
			return nil
		}
	}
	if !accepted {
		return &AgyTermsError{}
	}
	for _, key := range agyOnboardingKeys {
		state[key] = true
	}
	return writeAgyOnboarding(file, state)
}

// writeAgyOnboarding replaces file at once, as another agy may read it.
func writeAgyOnboarding(file string, state map[string]any) error {
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	next, err := os.CreateTemp(filepath.Dir(file), "onboarding-*") // only its owner may read it, as agy has it
	if err != nil {
		return err
	}
	_, err = next.Write(raw)
	if err = errors.Join(err, next.Close()); err == nil {
		err = os.Rename(next.Name(), file)
	}
	if err != nil {
		_ = os.Remove(next.Name())
	}
	return err
}

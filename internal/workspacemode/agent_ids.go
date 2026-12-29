package workspacemode

import (
	"regexp"

	"github.com/google/uuid"
)

var agentIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidAgentID reports whether agentId matches AgentWorktrees.AGENT_ID.
func ValidAgentID(agentID string) bool {
	return agentIDPattern.MatchString(agentID)
}

// readableWorkIDPattern is a work item's "<project>-<number>".
var readableWorkIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*-[0-9]+$`)

// workQualifiedIDOf is the readable id of an agent's work item: the entityId its start gave, or the
// workId when that is one already. Nil without a work item, and never a UUID, which the host may
// have sent for either.
func workQualifiedIDOf(workID, entityID string) *string {
	if isJavaBlank(workID) {
		return nil
	}
	for _, id := range []string{entityID, workID} {
		if readableWorkIDPattern.MatchString(id) && uuid.Validate(id) != nil {
			return &id
		}
	}
	return nil
}

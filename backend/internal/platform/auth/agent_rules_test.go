package auth

import "testing"

func TestAgentMethodRules(t *testing.T) {
	claim := MethodRules["/dev.v1.WorkItemService/ClaimWorkItem"]
	if !contains(claim.Roles, "AGENT_DEV") || !claim.Write {
		t.Fatalf("claim rule = %+v, want AGENT_DEV write", claim)
	}
	for _, method := range []string{
		"/dev.v1.WorkItemService/AssignWorkItem",
		"/dev.v1.WorkItemService/CreateWorkItem",
		"/dev.v1.VersionService/SubmitRelease",
	} {
		if contains(MethodRules[method].Roles, "AGENT_DEV") {
			t.Fatalf("%s must not allow AGENT_DEV", method)
		}
	}
	if !contains(MethodRules["/dev.v1.WorkItemService/TransitionWorkItem"].Roles, "AGENT_DEV") ||
		!contains(MethodRules["/dev.v1.WorkItemService/AddComment"].Roles, "AGENT_DEV") ||
		!contains(MethodRules["/dev.v1.WorkLogService/LogWork"].Roles, "AGENT_DEV") {
		t.Fatal("agent core write rules missing AGENT_DEV")
	}
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

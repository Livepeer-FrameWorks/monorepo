package credentials

import (
	"strings"
	"testing"
)

func TestPlanServiceTokenRotationWalksBeginPromoteFinish(t *testing.T) {
	env := map[string]string{ServiceTokenKey: "old-token"}

	begin, err := PlanServiceTokenRotation(ServiceTokenRotationBegin, env)
	if err != nil {
		t.Fatal(err)
	}
	next := begin.Set[ServiceTokenAcceptedKey]
	if len(next) != 64 || next == "old-token" || len(begin.Set) != 1 || len(begin.Delete) != 0 {
		t.Fatalf("begin = %+v, want only a fresh SERVICE_TOKEN_ACCEPTED", begin)
	}
	env[ServiceTokenAcceptedKey] = next
	if validateErr := ValidateServiceTokenRotation(env); validateErr != nil {
		t.Fatal(validateErr)
	}
	if _, restartErr := PlanServiceTokenRotation(ServiceTokenRotationBegin, env); restartErr == nil {
		t.Fatal("begin restarted a rotation in progress")
	}

	promote, err := PlanServiceTokenRotation(ServiceTokenRotationPromote, env)
	if err != nil {
		t.Fatal(err)
	}
	if promote.Set[ServiceTokenKey] != next || promote.Set[ServiceTokenAcceptedKey] != "old-token" {
		t.Fatalf("promote = %+v, want the new token sent and the old one accepted", promote)
	}
	for key, value := range promote.Set {
		env[key] = value
	}

	finish, err := PlanServiceTokenRotation(ServiceTokenRotationFinish, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(finish.Set) != 0 || len(finish.Delete) != 1 || finish.Delete[0] != ServiceTokenAcceptedKey {
		t.Fatalf("finish = %+v, want only SERVICE_TOKEN_ACCEPTED removed", finish)
	}
}

func TestPlanServiceTokenRotationRefusesStepsOutOfOrder(t *testing.T) {
	idle := map[string]string{ServiceTokenKey: "old-token"}
	for _, stage := range []ServiceTokenRotationStage{ServiceTokenRotationPromote, ServiceTokenRotationFinish, "swap"} {
		if _, err := PlanServiceTokenRotation(stage, idle); err == nil {
			t.Fatalf("%s ran without a rotation in progress", stage)
		}
	}
	if _, err := PlanServiceTokenRotation(ServiceTokenRotationBegin, map[string]string{}); err == nil {
		t.Fatal("begin ran without a SERVICE_TOKEN")
	}
}

func TestValidateSharedRejectsAMisimportedRotationPeer(t *testing.T) {
	values, err := GenerateSharedDeploymentMaterial()
	if err != nil {
		t.Fatal(err)
	}
	values[ServiceTokenAcceptedKey] = values[ServiceTokenKey]
	if err := ValidateShared(values); err == nil || !strings.Contains(err.Error(), ServiceTokenAcceptedKey) {
		t.Fatalf("ValidateShared = %v, want a refusal of SERVICE_TOKEN_ACCEPTED equal to SERVICE_TOKEN", err)
	}
	values[ServiceTokenAcceptedKey] = "change-me"
	if err := ValidateShared(values); err == nil {
		t.Fatal("placeholder SERVICE_TOKEN_ACCEPTED accepted")
	}
	delete(values, ServiceTokenAcceptedKey)
	if err := ValidateShared(values); err != nil {
		t.Fatal(err)
	}
}

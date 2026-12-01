package noderelay

import "testing"

func TestPrivateAddressesAllowed(t *testing.T) {
	const ownerA, ownerB = "5eed517e-ba5e-da7a-517e-ba5eda7a0001", "5eed517e-ba5e-da7a-517e-ba5eda7a0002"
	private := func(id, owner string) ClusterFacts {
		return ClusterFacts{ID: id, OwnerTenantID: owner, Class: "tenant_private", OfficialKnown: true}
	}
	official := func(id, owner string) ClusterFacts {
		return ClusterFacts{ID: id, OwnerTenantID: owner, Class: "platform_official", Official: true, OfficialKnown: true}
	}
	with := func(facts ClusterFacts, change func(*ClusterFacts)) ClusterFacts {
		change(&facts)
		return facts
	}
	stale := func(facts ClusterFacts) ClusterFacts {
		return with(facts, func(f *ClusterFacts) { f.Official, f.OfficialKnown = false, false })
	}

	cases := []struct {
		name         string
		source, dest ClusterFacts
		want         bool
	}{
		{"nothing known", ClusterFacts{}, ClusterFacts{}, false},
		{"same owner, different clusters", private("a", ownerA), private("b", ownerA), true},
		{"same owner, same cluster", private("a", ownerA), private("a", ownerA), true},
		{"same owner, different case and spaces", private(" A ", " 5EED517E-BA5E-DA7A-517E-BA5EDA7A0001\t"), private("b", ownerA), true},
		{"same owner across classes", private("a", ownerA), official("b", ownerA), true},
		{"same owner with unknown classes", ClusterFacts{ID: "a", OwnerTenantID: ownerA}, ClusterFacts{ID: "b", OwnerTenantID: ownerA}, true},
		{"same owner while the official list is stale", stale(private("a", ownerA)), stale(official("b", ownerA)), true},
		{"different owners", private("a", ownerA), private("b", ownerB), false},
		{"customer source and platform destination", private("a", ownerA), official("b", ownerB), false},
		{"platform source and customer destination", official("a", ownerB), private("b", ownerA), false},
		{"customer and platform without an owner", private("a", ownerA), official("b", ""), false},
		{"two empty owners", private("a", ""), private("b", " "), false},
		{"same cluster without an owner", private("a", ""), private("a", ""), false},
		{"one empty owner", private("a", ownerA), private("b", ""), false},
		{"missing source cluster", private("", ownerA), private("b", ownerA), false},
		{"blank destination cluster", private("a", ownerA), private(" ", ownerA), false},
		{"both without a cluster", private("", ownerA), private("", ownerA), false},
		{"platform clusters with different owners", official("a", ownerA), official("b", ownerB), true},
		{"platform clusters without owners", official("a", ""), official("b", ""), true},
		{"platform class with different case and spaces", with(official("a", ownerA), func(f *ClusterFacts) { f.Class = " Platform_Official " }), official("b", ownerB), true},
		{"platform clusters, source list is stale", stale(official("a", ownerA)), official("b", ownerB), false},
		{"platform clusters, destination list is stale", official("a", ownerA), stale(official("b", ownerB)), false},
		{"flag without a fresh list", with(official("a", ownerA), func(f *ClusterFacts) { f.OfficialKnown = false }), official("b", ownerB), false},
		{"platform class without the flag", with(official("a", ownerA), func(f *ClusterFacts) { f.Official = false }), official("b", ownerB), false},
		{"flag without a class", with(official("a", ownerA), func(f *ClusterFacts) { f.Class = "" }), official("b", ownerB), false},
		{"conflicting source with the same owner", with(private("a", ownerA), func(f *ClusterFacts) { f.Official = true }), private("b", ownerA), false},
		{"conflicting destination with the same owner", private("a", ownerA), with(private("b", ownerA), func(f *ClusterFacts) { f.Official = true }), false},
		{"conflicting marketplace cluster", with(private("a", ownerA), func(f *ClusterFacts) { f.Class, f.Official = "Third_Party_Marketplace", true }), private("b", ownerA), false},
		{"conflicting unknown class", with(private("a", ownerA), func(f *ClusterFacts) { f.Class, f.Official = "other", true }), private("b", ownerA), false},
		{"platform flag and class with one conflicting peer", official("a", ownerA), with(official("b", ownerB), func(f *ClusterFacts) { f.Class = "tenant_private" }), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := PrivateAddressesAllowed(tc.source, tc.dest); got != tc.want {
				t.Errorf("source to destination = %v, want %v", got, tc.want)
			}
			if got := PrivateAddressesAllowed(tc.dest, tc.source); got != tc.want {
				t.Errorf("destination to source = %v, want %v", got, tc.want)
			}
		})
	}
}

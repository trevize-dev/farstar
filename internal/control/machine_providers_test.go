package control

import "testing"

func TestMachineProvidersAreOffByDefault(t *testing.T) {
	off := &Server{}
	for _, name := range []string{"docker", "host"} {
		if off.providerAllowed(name) {
			t.Errorf("%s is allowed on a server that did not enable it", name)
		}
	}
	if !off.providerAllowed("daytona") {
		t.Error("a remote provider needs no opt-in")
	}
	on := &Server{cfg: Config{MachineProviders: []string{"docker"}}}
	if !on.providerAllowed("docker") || on.providerAllowed("host") {
		t.Error("only the listed machine provider is allowed")
	}
}

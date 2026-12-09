package repocheck

import (
	"testing"
)

// A services declaration in any form but a block mapping (a flow mapping a
// formatter may emit, a flow list, a scalar) is refused, never read as "no
// services", so a container with no local provider cannot slip past.
func TestCheckServicesRefusesAServicesFormItCannotRead(t *testing.T) {
	for name, services := range map[string]string{
		"flow mapping":         "    services: {mail: {image: z}}\n",
		"flow mapping comment": "    services: {mail: {image: z}} # c\n",
		"flow list":            "    services: [mail]\n",
		"scalar":               "    services: mail\n",
		"quoted scalar":        "    services: \"mail\"\n",
		"quoted empty":         "    services: \"\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			wantViolation(t, serviceFixture(services, envBoth, nil, nil), "services is not a block mapping")
		})
	}
	// An empty or null services key still declares none (the integration
	// step's endpoints are required whatever services are declared).
	wantClean(t, serviceFixture("    services:\n", envBoth, nil, nil))
	wantClean(t, serviceFixture("    services: ~\n", envBoth, nil, nil))
	wantClean(t, serviceFixture("    services: null\n", envBoth, nil, nil))
	wantViolation(t, serviceFixture("    services: null\n", "        env:\n", nil, nil), "does not set DB_URL")
}

// An endpoint set to an empty value in any YAML spelling is unset: quoted
// scalars are decoded before the guard reads them.
func TestCheckServicesRefusesEveryEmptyEndpointSpelling(t *testing.T) {
	for name, value := range map[string]string{
		"double quoted":         `""`,
		"single quoted":         `''`,
		"double quoted blank":   `"  "`,
		"single quoted comment": `'' # c`,
		"tilde":                 `~`,
		"null":                  `null`,
		"bare":                  ``,
	} {
		t.Run(name, func(t *testing.T) {
			env := "        env:\n          DB_URL: " + value + "\n          CACHE_ADDR: b\n"
			wantViolation(t, serviceFixture(svcBoth, env, nil, nil), "does not set DB_URL")
		})
	}
	// A quoted non-empty endpoint is set.
	wantClean(t, serviceFixture(svcBoth, "        env:\n          DB_URL: \"postgres://x\"\n          CACHE_ADDR: 'b'\n", nil, nil))
	// An env value that is not a scalar, or an env that is not a block mapping, is refused.
	wantViolation(t, serviceFixture(svcBoth, "        env:\n          DB_URL: {a: b}\n          CACHE_ADDR: b\n", nil, nil), "env DB_URL is not a scalar")
	wantViolation(t, serviceFixture(svcBoth, "        env: {DB_URL: a, CACHE_ADDR: b}\n", nil, nil), "env is not a block mapping")
}

func TestScalarDecodesQuotedText(t *testing.T) {
	for src, want := range map[string]string{
		`"a b"`:      "a b",
		`'it''s'`:    "it's",
		`"q\"x\\y"`:  `q"x\y`,
		`"a\nb"`:     "a\nb",
		`'a' # note`: "a",
		`plain`:      "plain",
		`~`:          "",
	} {
		n, err := scalar(src, 1)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		if n.text != want {
			t.Fatalf("%s: got %q, want %q", src, n.text, want)
		}
	}
	for _, src := range []string{`"open`, `'open`, `"a" b`, `"a"#c`, `"\q"`, `"a\`} {
		if _, err := scalar(src, 1); err == nil {
			t.Fatalf("%s: want an error", src)
		}
	}
	if n, _ := scalar("{a: b}", 1); !n.flow {
		t.Fatal("a flow mapping is not marked flow")
	}
}

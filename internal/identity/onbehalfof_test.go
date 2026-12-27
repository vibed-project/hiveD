package identity

import (
	"context"
	"testing"
	"time"
)

var alice = Person{Issuer: "https://id.example.com", Subject: "248289761001"}

func TestRunTokensCarryOnBehalfOf(t *testing.T) {
	iss, v, _ := newPair(t)
	g := runGrant(time.Hour)
	g.OnBehalfOf = alice
	for name, issue := range map[string]func(RunGrant) (string, error){
		"bootstrap": func(g RunGrant) (string, error) { g.TTL = time.Minute; return iss.Bootstrap(g) },
		"run":       iss.Run,
	} {
		tok, err := issue(g)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		p, err := v.Verify(context.Background(), tok)
		if err != nil {
			t.Fatalf("%s: Verify: %v", name, err)
		}
		if p.OnBehalfOf != alice {
			t.Errorf("%s: OnBehalfOf = %+v, want %+v", name, p.OnBehalfOf, alice)
		}
		if !p.Person.IsZero() {
			t.Errorf("%s: a Keeper token produced a signed-in Person %+v", name, p.Person)
		}
	}
	// Absent means nobody, and leaves the claims out.
	tok, err := iss.Run(runGrant(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if p, err := v.Verify(context.Background(), tok); err != nil || !p.OnBehalfOf.IsZero() {
		t.Fatalf("Verify = %+v, %v; want nobody", p, err)
	}
}

func TestOnBehalfOfMustBeAWholePerson(t *testing.T) {
	iss, v, key := newPair(t)
	for name, p := range map[string]Person{
		"subject only": {Subject: "alice"},
		"issuer only":  {Issuer: "https://id.example.com"},
		"plain http":   {Issuer: "http://id.example.com", Subject: "alice"},
	} {
		g := runGrant(time.Hour)
		g.OnBehalfOf = p
		if _, err := iss.Run(g); err == nil {
			t.Errorf("%s: issued", name)
		}
	}
	run := func(c map[string]any) { c["use"], c["run"], c["attempt"] = "run", "run-1", 1 }
	forged := map[string]string{
		"subject without issuer": forge(t, key, func(c map[string]any) { run(c); c["onBehalfOf"] = "alice" }),
		"issuer without subject": forge(t, key, func(c map[string]any) { run(c); c["onBehalfOfIss"] = alice.Issuer }),
		"operator acting for someone": forge(t, key, func(c map[string]any) {
			c["onBehalfOf"], c["onBehalfOfIss"] = alice.Subject, alice.Issuer
		}),
	}
	for name, tok := range forged {
		if p, err := v.Verify(context.Background(), tok); err == nil {
			t.Errorf("%s: accepted as %+v", name, p)
		}
	}
}

func TestPersonValidate(t *testing.T) {
	long := make([]byte, 256)
	for i := range long {
		long[i] = 'a'
	}
	tests := map[string]struct {
		p  Person
		ok bool
	}{
		"nobody":            {Person{}, true},
		"https":             {alice, true},
		"https with a path": {Person{"https://login.example.com/realms/acme", "a"}, true},
		"http on localhost": {Person{"http://localhost:8080", "a"}, true},
		"http on 127.0.0.1": {Person{"http://127.0.0.1:5556/dex", "a"}, true},
		"http elsewhere":    {Person{"http://id.example.com", "a"}, false},
		"no scheme":         {Person{"id.example.com", "a"}, false},
		"user info":         {Person{"https://u@id.example.com", "a"}, false},
		"fragment":          {Person{"https://id.example.com#x", "a"}, false},
		"empty subject":     {Person{"https://id.example.com", ""}, false},
		"256 characters":    {Person{"https://id.example.com", string(long)}, false},
		"255 characters":    {Person{"https://id.example.com", string(long[:255])}, true},
		"tab in subject":    {Person{"https://id.example.com", "a\tb"}, false},
	}
	for name, tc := range tests {
		if err := tc.p.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: Validate() = %v, want ok=%v", name, err, tc.ok)
		}
	}
}

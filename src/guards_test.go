package src

import "testing"

func TestValidateHDHRLineup(t *testing.T) {
	if err := validateHDHRLineup([]interface{}{map[string]interface{}{"GuideNumber": "2.1"}}); err != nil {
		t.Fatalf("non-empty lineup refused: %v", err)
	}
	if err := validateHDHRLineup([]interface{}{}); err == nil {
		t.Fatal("empty lineup accepted")
	}
	if err := validateHDHRLineup(map[string]interface{}{}); err == nil {
		t.Fatal("non-array lineup accepted")
	}
	if err := validateHDHRLineup(nil); err == nil {
		t.Fatal("nil lineup accepted")
	}
}

func TestXEPGWipeGuardBlocked(t *testing.T) {
	cases := []struct {
		channels, active int
		databaseNil      bool
		blocked          bool
	}{
		{164000, 0, false, true},     // upstream failure against a real database
		{164000, 5000, false, false}, // normal refresh
		{0, 0, false, false},         // first run, genuinely empty
		{0, 0, true, true},           // failed load must not be saved back
		{10, 5, true, true},          // nil database never proceeds
	}
	for _, c := range cases {
		if got := xepgWipeGuardBlocked(c.channels, c.active, c.databaseNil); got != c.blocked {
			t.Errorf("xepgWipeGuardBlocked(%d, %d, %v) = %v, want %v", c.channels, c.active, c.databaseNil, got, c.blocked)
		}
	}
}

func TestCheckXMLCompatibilityRefusesEmptyGuide(t *testing.T) {
	if err := checkXMLCompatibility("test", []byte(`<tv></tv>`)); err == nil {
		t.Fatal("empty XMLTV guide accepted")
	}
	if err := checkXMLCompatibility("test", []byte(`<tv><channel id="a"><display-name>A</display-name></channel></tv>`)); err == nil {
		t.Fatal("XMLTV guide without programmes accepted")
	}
}

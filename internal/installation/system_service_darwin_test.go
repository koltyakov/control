package installation

import (
	"encoding/xml"
	"strings"
	"testing"
)

func TestLaunchDaemonSystemStartup(t *testing.T) {
	plist := systemLaunchPlist("/usr/local/bin/control & tools", "/Library/Application Support/control/node.json")
	var parsed any
	if err := xml.Unmarshal([]byte(plist), &parsed); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"com.koltyakov.control.", "/usr/local/bin/control &amp; tools", "/Library/Application Support/control/node.json", "<key>RunAtLoad</key><true/>", "<key>SuccessfulExit</key><false/>"} {
		if !strings.Contains(plist, want) {
			t.Fatalf("system plist missing %q: %s", want, plist)
		}
	}
}

func TestRegisteredSystemLauncherReadsEitherPlistGeneration(t *testing.T) {
	const binary, config = "/usr/local/bin/control & tools", "/Library/Application Support/control/node.json"
	original := systemLaunchPlist(binary, config)
	label := "com.koltyakov.control." + systemServiceID(config)
	for _, content := range []string{original, associatedPlist(label, original)} {
		if got, ok := systemPlistLauncher([]byte(content), config); !ok || got != binary {
			t.Fatalf("launcher = %q, %v", got, ok)
		}
		if _, ok := systemPlistLauncher([]byte(content), "/other/node.json"); ok {
			t.Fatal("accepted another profile's plist")
		}
	}
	if _, ok := systemPlistLauncher([]byte(strings.Replace(original, "Managed by control", "Custom", 1)), config); ok {
		t.Fatal("accepted an unmanaged plist")
	}
}

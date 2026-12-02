package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func yamlMapping(t *testing.T, doc string) *yaml.Node {
	t.Helper()
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(doc), &node); err != nil {
		t.Fatalf("yaml.Unmarshal(%q) error = %v", doc, err)
	}
	if len(node.Content) == 0 {
		t.Fatalf("yaml.Unmarshal(%q) produced no content", doc)
	}
	return node.Content[0]
}

func TestCoverageSecureModelListYAML(t *testing.T) {
	list := SecureModelList{
		{ModelName: "m", Model: "m", APIKeys: SimpleSecureStrings("k0")},
		{ModelName: "m", Model: "m", APIKeys: SimpleSecureStrings("k1")},
	}
	out, err := list.MarshalYAML()
	if err != nil {
		t.Fatalf("MarshalYAML error = %v", err)
	}
	blob, err := yaml.Marshal(out)
	if err != nil {
		t.Fatalf("MarshalYAML encode error = %v", err)
	}
	if !strings.Contains(string(blob), "m:0") || !strings.Contains(string(blob), "m:1") {
		t.Fatalf("MarshalYAML = %s", blob)
	}

	target := SecureModelList{
		{ModelName: "m", Model: "m"},
		{ModelName: "m", Model: "m"},
	}
	node := yamlMapping(t, "\"m:0\":\n  api_keys: [\"k0\"]\n\"m:1\":\n  api_keys: [\"k1\"]\n")
	if err := target.UnmarshalYAML(node); err != nil {
		t.Fatalf("UnmarshalYAML error = %v", err)
	}
	if got := target[0].APIKeys.Values(); len(got) != 1 || got[0] != "k0" {
		t.Fatalf("target[0] APIKeys = %v", got)
	}
	if got := target[1].APIKeys.Values(); len(got) != 1 || got[0] != "k1" {
		t.Fatalf("target[1] APIKeys = %v", got)
	}

	// Fallback keyed by plain model name when the indexed key is absent.
	plain := SecureModelList{{ModelName: "solo", Model: "solo"}}
	if err := plain.UnmarshalYAML(yamlMapping(t, "solo:\n  api_keys: [\"k\"]\n")); err != nil {
		t.Fatalf("UnmarshalYAML(plain) error = %v", err)
	}
	if got := plain[0].APIKeys.Values(); len(got) != 1 || got[0] != "k" {
		t.Fatalf("plain fallback APIKeys = %v", got)
	}
	if err := plain.UnmarshalYAML(yamlMapping(t, "solo: 7\n")); err == nil {
		t.Fatal("UnmarshalYAML(non-mapping) expected error")
	}
}

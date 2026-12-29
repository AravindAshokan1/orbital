package handler

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseImportCSV(t *testing.T) {
	tests := []struct {
		name        string
		csv         string
		defaultType string
		want        []map[string]any
	}{
		{
			name: "dotted columns build link objects; empty cells are missing fields",
			csv:  "type,serviceTag,hostname,rack.name,dataCenter.orbId\nServer,ABC1,h1,R1,east:datacenter-east\nServer,ABC2,,R1,\n",
			want: []map[string]any{
				{"type": "Server", "serviceTag": "ABC1", "hostname": "h1", "rack": map[string]any{"name": "R1"},
					"dataCenter": map[string]any{"orbId": "east:datacenter-east"}},
				{"type": "Server", "serviceTag": "ABC2", "rack": map[string]any{"name": "R1"}},
			},
		},
		{
			name: "two levels of dotted path nest",
			csv:  "type,clusterBackupEtcd.cluster.type,clusterBackupEtcd.cluster.name\nEtcdBackup,EksaKubernetesCluster,demo\n",
			want: []map[string]any{{"type": "EtcdBackup", "clusterBackupEtcd": map[string]any{
				"cluster": map[string]any{"type": "EksaKubernetesCluster", "name": "demo"}}}},
		},
		{
			name:        "a byte-order mark is ignored, and the default type fills a missing type column",
			csv:         "\ufeffserviceTag\nABC1\n",
			defaultType: "Server",
			want:        []map[string]any{{"serviceTag": "ABC1", "type": "Server"}},
		},
		{
			name: "blank rows are skipped",
			csv:  "type,name\nRack,R1\n,\nRack,R2\n",
			want: []map[string]any{{"type": "Rack", "name": "R1"}, {"type": "Rack", "name": "R2"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseImportCSV(strings.NewReader(tt.csv), tt.defaultType)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got  %v\nwant %v", got, tt.want)
			}
		})
	}
	if _, err := parseImportCSV(strings.NewReader(""), ""); err == nil {
		t.Error("an empty CSV parsed without error")
	}
}

func TestCSVValue(t *testing.T) {
	tests := []struct {
		typeName, in string
		want         any
	}{
		{"Int", "42", float64(42)},
		{"Float", "1.5", 1.5},
		{"Boolean", "true", true},
		{"Int", "seven", "seven"}, // left as a string, so validation refuses it by name
		{"String", "42", "42"},
	}
	for _, tt := range tests {
		if got := csvValue(tt.typeName, tt.in); got != tt.want {
			t.Errorf("csvValue(%s, %q) = %#v, want %#v", tt.typeName, tt.in, got, tt.want)
		}
	}
}

func TestParseImportJSON_ArrayOrObject(t *testing.T) {
	recs, ns, err := parseImportJSON([]byte(`[{"type":"Rack","name":"R1"}]`))
	if err != nil || len(recs) != 1 || ns != "" {
		t.Errorf("array: recs=%v ns=%q err=%v", recs, ns, err)
	}
	recs, ns, err = parseImportJSON([]byte(`{"namespace":"east","records":[{"type":"Rack","name":"R1"}]}`))
	if err != nil || len(recs) != 1 || ns != "east" {
		t.Errorf("object: recs=%v ns=%q err=%v", recs, ns, err)
	}
	if _, _, err := parseImportJSON([]byte(`{nope`)); err == nil {
		t.Error("invalid JSON parsed without error")
	}
}

func TestLooksLikeCSV(t *testing.T) {
	tests := []struct {
		name, ct, data string
		want           bool
	}{
		{"a.csv", "", `{"x":1}`, true},
		{"a.txt", "text/csv", "x", true},
		{"a.json", "application/json", `[{"type":"Rack"}]`, false},
		{"upload", "", "type,name\nRack,R1", true},
		{"upload", "", "  {\"records\":[]}", false},
	}
	for _, tt := range tests {
		if got := looksLikeCSV(tt.name, tt.ct, []byte(tt.data)); got != tt.want {
			t.Errorf("looksLikeCSV(%q, %q, %q) = %v, want %v", tt.name, tt.ct, tt.data, got, tt.want)
		}
	}
}

func TestParseByteSize(t *testing.T) {
	tests := []struct {
		in   string
		want int64
	}{
		{"10M", 10 << 20},
		{"10MB", 10 << 20},
		{"512k", 512 << 10},
		{"2G", 2 << 30},
		{"1024", 1024},
		{"", 0},
		{"lots", 0},
	}
	for _, tt := range tests {
		if got := parseByteSize(tt.in); got != tt.want {
			t.Errorf("parseByteSize(%q) = %d, want %d", tt.in, got, tt.want)
		}
	}
	if got := byteSizeLabel(10 << 20); got != "10 MB" {
		t.Errorf("byteSizeLabel(10 MiB) = %q, want 10 MB", got)
	}
}

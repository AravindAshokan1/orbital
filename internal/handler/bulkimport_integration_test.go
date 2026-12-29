//go:build integration

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/armada/orbital/ent"
	"github.com/armada/orbital/ent/user"
	"github.com/armada/orbital/internal/approval"
	"github.com/armada/orbital/internal/testutil"
	"github.com/labstack/echo/v4"
)

// Bulk import tests, each named for the behaviour it holds to. The decisions
// behind them: docs/reference/BULK-IMPORT.md.

type biFixture struct {
	ns    string
	db    *ent.Client
	gql   *GraphQL
	crh   *ChangeRequest
	bi    *BulkImport
	audit *AuditHandler
}

// newBIFixture is a namespace holding one data center, as a seeded one does.
func newBIFixture(t *testing.T) *biFixture {
	t.Helper()
	f := newEmptyBIFixture(t)
	if _, err := postGraphQL(context.Background(), testutil.DGraphURL(),
		`mutation($n: [AddNamespaceInput!]!) { addNamespace(input: $n, upsert: true) { numUids } }`,
		map[string]any{"n": []any{map[string]any{"name": f.ns}}}); err != nil {
		t.Fatalf("seed namespace: %v", err)
	}
	f.seed(t, "DataCenter", map[string]any{"orbId": f.dc(), "name": f.ns})
	return f
}

// newEmptyBIFixture names a namespace that does not exist yet.
func newEmptyBIFixture(t *testing.T) *biFixture {
	t.Helper()
	db := testutil.NewTestDB(t)
	gql := NewGraphQL(testutil.DGraphURL(), db, slog.Default(), false,
		WithFieldSource(NewSharedFieldSource(testutil.DGraphURL(), ViewsSource{Path: testutil.ViewsPath()}, slog.Default())))
	crh := NewChangeRequest(db, gql, testutil.DGraphURL(), liveViews(t, testutil.DGraphURL()), slog.Default())
	f := &biFixture{ns: fmt.Sprintf("bi%d", time.Now().UnixNano()%1_000_000_000), db: db, gql: gql, crh: crh,
		bi: NewBulkImport(gql, crh, db, slog.Default()), audit: &AuditHandler{db: db, logger: slog.Default()}}
	t.Cleanup(func() { deleteNamespaceNodes(f.ns) })
	return f
}

func (f *biFixture) namespaceExists(t *testing.T) bool {
	t.Helper()
	ok, err := namespaceExists(context.Background(), testutil.DGraphURL(), f.ns)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func (f *biFixture) dc() string { return f.ns + ":datacenter-" + f.ns }

// seed writes a record straight to DGraph, bypassing orbital.
func (f *biFixture) seed(t *testing.T, typ string, rec map[string]any) {
	t.Helper()
	in := map[string]any{"namespace": f.ns, "version": 1}
	for k, v := range rec {
		in[k] = v
	}
	if typ != "DataCenter" && typ != "Rack" && in["dataCenter"] == nil && typ == "Server" {
		in["dataCenter"] = map[string]any{"orbId": f.dc()}
	}
	q := fmt.Sprintf(`mutation($i: [Add%sInput!]!) { add%s(input: $i, upsert: true) { numUids } }`, typ, typ)
	if _, err := postGraphQL(context.Background(), testutil.DGraphURL(), q, map[string]any{"i": []any{in}}); err != nil {
		t.Fatalf("seed %s: %v", typ, err)
	}
}

func (f *biFixture) query(t *testing.T, q string) map[string]any {
	t.Helper()
	data, err := postGraphQL(context.Background(), testutil.DGraphURL(), q, nil)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	return data
}

func (f *biFixture) exists(t *testing.T, orbID string) bool {
	t.Helper()
	data := f.query(t, fmt.Sprintf(`{ q: queryConfigItem(filter: {orbId: {eq: %q}}) { orbId } }`, orbID))
	rows, _ := data["q"].([]any)
	return len(rows) > 0
}

func (f *biFixture) server(t *testing.T, tag string) map[string]any {
	t.Helper()
	data := f.query(t, fmt.Sprintf(`{ s: getServer(orbId: %q) { orbId hostname serialNumber rackPosition version createdBy createdAt updatedBy updatedAt rack { orbId } dataCenter { orbId } } }`,
		f.ns+":server-"+tag))
	s, _ := data["s"].(map[string]any)
	return s
}

type biResult struct {
	status int
	resp   bulkImportResponse
	body   string
}

func (f *biFixture) post(t *testing.T, role user.Role, params string, records ...map[string]any) biResult {
	t.Helper()
	recs := make([]map[string]any, len(records))
	copy(recs, records)
	raw, _ := json.Marshal(map[string]any{"namespace": f.ns, "records": recs})
	return f.postRaw(t, role, params, raw)
}

func (f *biFixture) postRaw(t *testing.T, role user.Role, params string, raw []byte) biResult {
	t.Helper()
	return f.send(t, role, params, echo.MIMEApplicationJSON, raw)
}

// postFile uploads a file with the namespace as a form field, as the page does.
func (f *biFixture) postFile(t *testing.T, role user.Role, params, name string, data []byte) biResult {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("namespace", f.ns)
	fw, _ := w.CreateFormFile("file", name)
	_, _ = fw.Write(data)
	_ = w.Close()
	return f.send(t, role, params, w.FormDataContentType(), body.Bytes())
}

func (f *biFixture) send(t *testing.T, role user.Role, params, contentType string, raw []byte) biResult {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/bulk-import?"+params, bytes.NewReader(raw))
	req.Header.Set(echo.HeaderContentType, contentType)
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(req, rec)
	c.Set("user_email", "importer@test.com")
	c.Set("role", string(role))
	if err := f.bi.Import(c); err != nil {
		var he *echo.HTTPError
		if errors.As(err, &he) {
			return biResult{status: he.Code, body: fmt.Sprint(he.Message)}
		}
		t.Fatalf("import: %v", err)
	}
	var out bulkImportResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return biResult{status: rec.Code, resp: out, body: rec.Body.String()}
}

func srv(tag string, extra map[string]any) map[string]any {
	r := map[string]any{"type": "Server", "serviceTag": tag}
	for k, v := range extra {
		r[k] = v
	}
	return r
}

func (f *biFixture) dcLink() map[string]any { return map[string]any{"orbId": f.dc()} }

func entry(t *testing.T, r biResult, i int) bulkImportEntry {
	t.Helper()
	if i >= len(r.resp.Plan.Records) {
		t.Fatalf("plan has %d records, want index %d (status %d, body %s)", len(r.resp.Plan.Records), i, r.status, r.body)
	}
	return r.resp.Plan.Records[i]
}

func deleteNamespaceNodes(ns string) {
	base := strings.TrimSuffix(testutil.DGraphURL(), "/graphql")
	raw, err := postDQL(context.Background(), base+"/query", "application/dql",
		[]byte(fmt.Sprintf(`{ q(func: eq(ConfigItem.namespace, %q)) { uid } n(func: eq(Namespace.name, %q)) { uid } }`, ns, ns)))
	if err != nil {
		return
	}
	var out struct {
		Data struct {
			Q []struct {
				UID string `json:"uid"`
			} `json:"q"`
			N []struct {
				UID string `json:"uid"`
			} `json:"n"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return
	}
	out.Data.Q = append(out.Data.Q, out.Data.N...)
	if len(out.Data.Q) == 0 {
		return
	}
	del := make([]map[string]any, len(out.Data.Q))
	for i, n := range out.Data.Q {
		del[i] = map[string]any{"uid": n.UID}
	}
	body, _ := json.Marshal(map[string]any{"delete": del})
	_, _ = postDQL(context.Background(), base+"/mutate?commitNow=true", "application/json", body)
}

// ── Plan ────────────────────────────────────────────────────────────────────

func TestBulkImport_DryRunPlansEachRecordAndWritesNothing(t *testing.T) {
	f := newBIFixture(t)
	f.seed(t, "Server", map[string]any{"orbId": f.ns + ":server-E1", "serviceTag": "E1", "hostname": "old"})
	f.seed(t, "Server", map[string]any{"orbId": f.ns + ":server-E2", "serviceTag": "E2", "hostname": "same"})

	r := f.post(t, user.RoleReadonly, "dryRun=true",
		srv("N1", map[string]any{"dataCenter": f.dcLink()}),
		srv("E1", map[string]any{"hostname": "new"}),
		srv("E2", map[string]any{"hostname": "same"}),
		map[string]any{"type": "Server", "hostname": "no-key"},
	)
	if r.status != http.StatusOK {
		t.Fatalf("status %d: %s", r.status, r.body)
	}
	for i, want := range []string{"create", "update", "unchanged", "refused"} {
		if got := entry(t, r, i).Action; got != want {
			t.Errorf("record %d: action %q, want %q (%s)", i, got, want, entry(t, r, i).Reason)
		}
	}
	ch := entry(t, r, 1).Changes
	if len(ch) != 1 || ch[0].Field != "hostname" || ch[0].Before != "old" || ch[0].After != "new" {
		t.Errorf("update changes = %+v, want hostname old → new", ch)
	}
	if f.exists(t, f.ns+":server-N1") {
		t.Error("a dry run created a record")
	}
	if got := f.server(t, "E1")["hostname"]; got != "old" {
		t.Errorf("a dry run updated a record: hostname = %v", got)
	}
}

func TestBulkImport_DryRunNeedsReadonlyConfirmNeedsDev(t *testing.T) {
	f := newBIFixture(t)
	rec := srv("R1", map[string]any{"dataCenter": f.dcLink()})
	if r := f.post(t, user.RoleReadonly, "dryRun=true", rec); r.status != http.StatusOK {
		t.Errorf("readonly dry run: status %d, want 200", r.status)
	}
	if r := f.post(t, user.RoleReadonly, "", rec); r.status != http.StatusForbidden {
		t.Errorf("readonly confirm: status %d, want 403", r.status)
	}
	if f.exists(t, f.ns+":server-R1") {
		t.Error("a readonly confirm wrote a record")
	}
}

func TestBulkImport_PlanNamesTheCoveringPolicy(t *testing.T) {
	f := newBIFixture(t)
	if _, err := f.db.ApprovalPolicy.Create().SetActionType(approval.ActionTypeConfigMutation).
		SetNamespace(f.ns).SetRequiredApprovals(1).Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := f.post(t, user.RoleReadonly, "dryRun=true", srv("P1", map[string]any{"dataCenter": f.dcLink()}))
	if r.resp.Plan.ApprovalPolicy != f.ns {
		t.Errorf("approvalPolicy = %q, want %q", r.resp.Plan.ApprovalPolicy, f.ns)
	}
}

func TestBulkImport_NewRecordGetsTheOrbIdItsPatternBuilds(t *testing.T) {
	f := newBIFixture(t)
	r := f.post(t, user.RoleReadonly, "dryRun=true", srv("NEW1", map[string]any{"dataCenter": f.dcLink()}))
	if got, want := entry(t, r, 0).OrbID, f.ns+":server-NEW1"; got != want {
		t.Errorf("orbId = %q, want %q", got, want)
	}
}

func TestBulkImport_NaturalKeyMatchKeepsTheStoredOrbIdEvenInAnOlderShape(t *testing.T) {
	f := newBIFixture(t)
	f.seed(t, "Rack", map[string]any{"orbId": f.ns + ":R9", "name": "R9", "dataCenter": f.dcLink()})
	r := f.post(t, user.RoleReadonly, "dryRun=true",
		map[string]any{"type": "Rack", "name": "R9", "uHeight": 42, "dataCenter": f.dcLink()},
		srv("S9", map[string]any{"dataCenter": f.dcLink(), "rack": map[string]any{"type": "Rack", "name": "R9"}}))
	e := entry(t, r, 0)
	if e.Action != "update" || e.OrbID != f.ns+":R9" {
		t.Errorf("got %s %s (%s), want update of the stored %s:R9", e.Action, e.OrbID, e.Reason, f.ns)
	}
	// A link to that rack, made in the same file, points at the stored id too.
	if got := fmt.Sprint(entry(t, r, 1).Changes); entry(t, r, 1).Action != "create" || strings.Contains(got, "rack-R9") {
		t.Errorf("server plan = %s %v, want a create linking to the stored %s:R9", entry(t, r, 1).Action, got, f.ns)
	}
	if r := f.post(t, user.RoleDev, "", map[string]any{"type": "Rack", "name": "R9", "dataCenter": f.dcLink()},
		srv("S9", map[string]any{"dataCenter": f.dcLink(), "rack": map[string]any{"type": "Rack", "name": "R9"}})); r.status != http.StatusOK {
		t.Fatalf("confirm: status %d %s", r.status, r.body)
	}
	if rk, _ := f.server(t, "S9")["rack"].(map[string]any); rk["orbId"] != f.ns+":R9" {
		t.Errorf("server.rack = %v, want the stored %s:R9", f.server(t, "S9")["rack"], f.ns)
	}
}

func TestBulkImport_SuppliedOrbIdThatDiffersIsRefusedNamingTheExpectedId(t *testing.T) {
	f := newBIFixture(t)
	f.seed(t, "Server", map[string]any{"orbId": f.ns + ":server-S2", "serviceTag": "S2"})
	r := f.post(t, user.RoleReadonly, "dryRun=true",
		srv("T6", map[string]any{"orbId": f.ns + ":server-WRONG", "dataCenter": f.dcLink()}),
		srv("S2", map[string]any{"orbId": f.ns + ":server-OTHER"}),
	)
	if e := entry(t, r, 0); e.Action != "refused" || !strings.Contains(e.Reason, f.ns+":server-T6") {
		t.Errorf("new record: %s %q, want refused naming %s:server-T6", e.Action, e.Reason, f.ns)
	}
	if e := entry(t, r, 1); e.Action != "refused" || !strings.Contains(e.Reason, f.ns+":server-S2") {
		t.Errorf("matched record: %s %q, want refused naming the stored %s:server-S2", e.Action, e.Reason, f.ns)
	}
}

func TestBulkImport_MissingNaturalKeyIsRefusedNamingTheField(t *testing.T) {
	f := newBIFixture(t)
	r := f.post(t, user.RoleReadonly, "dryRun=true", map[string]any{"type": "Server", "hostname": "h", "dataCenter": f.dcLink()})
	if e := entry(t, r, 0); e.Action != "refused" || !strings.Contains(e.Reason, "serviceTag") {
		t.Errorf("got %s %q, want refused naming serviceTag", e.Action, e.Reason)
	}
}

func TestBulkImport_AmbiguousNaturalKeyIsRefusedNamingBoth(t *testing.T) {
	f := newBIFixture(t)
	f.seed(t, "Server", map[string]any{"orbId": f.ns + ":server-DUP", "serviceTag": "DUP"})
	f.seed(t, "Server", map[string]any{"orbId": f.ns + ":old-DUP", "serviceTag": "DUP"})
	r := f.post(t, user.RoleReadonly, "dryRun=true", srv("DUP", map[string]any{"hostname": "x"}))
	e := entry(t, r, 0)
	if e.Action != "refused" || !strings.Contains(e.Reason, f.ns+":server-DUP") || !strings.Contains(e.Reason, f.ns+":old-DUP") {
		t.Errorf("got %s %q, want refused naming both stored records", e.Action, e.Reason)
	}
}

func TestBulkImport_LinksResolveByOrbIdOrNaturalKeyAndReadBackFromBothEnds(t *testing.T) {
	f := newBIFixture(t)
	r := f.post(t, user.RoleDev, "",
		map[string]any{"type": "Rack", "name": "R1", "dataCenter": f.dcLink()},
		srv("L1", map[string]any{
			"rack":       map[string]any{"type": "Rack", "name": "R1"},
			"dataCenter": map[string]any{"type": "DataCenter", "name": f.ns},
		}),
	)
	if r.status != http.StatusOK || r.resp.Written != 2 {
		t.Fatalf("status %d written %d: %s", r.status, r.resp.Written, r.body)
	}
	s := f.server(t, "L1")
	if rk, _ := s["rack"].(map[string]any); rk["orbId"] != f.ns+":rack-R1" {
		t.Errorf("server.rack = %v, want %s:rack-R1", s["rack"], f.ns)
	}
	data := f.query(t, fmt.Sprintf(`{ r: getRack(orbId: %q) { servers { orbId } } d: getDataCenter(orbId: %q) { servers { orbId } racks { orbId } } }`,
		f.ns+":rack-R1", f.dc()))
	if !strings.Contains(fmt.Sprint(data["r"]), f.ns+":server-L1") {
		t.Errorf("rack.servers = %v, want it to list the server", data["r"])
	}
	if d := fmt.Sprint(data["d"]); !strings.Contains(d, f.ns+":server-L1") || !strings.Contains(d, f.ns+":rack-R1") {
		t.Errorf("dataCenter = %v, want it to list the server and the rack", d)
	}

	bad := f.post(t, user.RoleReadonly, "dryRun=true",
		srv("L2", map[string]any{"dataCenter": f.dcLink(), "rack": map[string]any{"type": "Rack", "name": "NOPE"}}),
		srv("L3", map[string]any{"dataCenter": f.dcLink(), "rack": map[string]any{"orbId": "elsewhere:rack-X"}}),
	)
	if e := entry(t, bad, 0); e.Action != "refused" || !strings.Contains(e.Reason, "does not exist") {
		t.Errorf("unresolvable link: %s %q, want refused", e.Action, e.Reason)
	}
	if e := entry(t, bad, 1); e.Action != "refused" || !strings.Contains(e.Reason, "another namespace") {
		t.Errorf("cross-namespace link: %s %q, want refused", e.Action, e.Reason)
	}
}

func TestBulkImport_ACreatedRecordWithoutADataCenterIsLinkedToTheChosenOne(t *testing.T) {
	f := newBIFixture(t)
	r := f.post(t, user.RoleDev, "",
		map[string]any{"type": "Rack", "name": "R1"},
		srv("N1", map[string]any{"rack": map[string]any{"type": "Rack", "name": "R1"}}),
	)
	if r.status != http.StatusOK || r.resp.Written != 2 {
		t.Fatalf("status %d written %d: %s", r.status, r.resp.Written, r.body)
	}
	if dc, _ := f.server(t, "N1")["dataCenter"].(map[string]any); dc["orbId"] != f.dc() {
		t.Errorf("server.dataCenter = %v, want %s", dc, f.dc())
	}
	data := f.query(t, fmt.Sprintf(`{ d: getDataCenter(orbId: %q) { servers { orbId } racks { orbId } } }`, f.dc()))
	if d := fmt.Sprint(data["d"]); !strings.Contains(d, f.ns+":server-N1") || !strings.Contains(d, f.ns+":rack-R1") {
		t.Errorf("dataCenter = %v, want it to list the server and the rack", d)
	}
}

func TestBulkImport_ARecordNamingAnotherDataCenterIsStillRefused(t *testing.T) {
	f := newBIFixture(t)
	r := f.post(t, user.RoleReadonly, "dryRun=true",
		srv("N2", map[string]any{"dataCenter": map[string]any{"type": "DataCenter", "name": "east-dc"}}))
	if e := entry(t, r, 0); e.Action != "refused" || !strings.Contains(e.Reason, "datacenter-east-dc, which does not exist") {
		t.Errorf("%s %q, want refused for the missing data center", e.Action, e.Reason)
	}
}

func TestBulkImport_WithTwoDataCentersInTheNamespaceARecordMustNameOne(t *testing.T) {
	f := newBIFixture(t)
	f.seed(t, "DataCenter", map[string]any{"orbId": f.ns + ":datacenter-second", "name": "second"})
	r := f.post(t, user.RoleReadonly, "dryRun=true", srv("N3", nil))
	if e := entry(t, r, 0); e.Action != "refused" || e.Reason != "dataCenter is required" {
		t.Errorf("%s %q, want refused: dataCenter is required", e.Action, e.Reason)
	}
}

func TestBulkImport_ThePageExampleImportsAsIs(t *testing.T) {
	f := newEmptyBIFixture(t)
	page, err := os.ReadFile("../../web/templates/orbital/pages/bulk-import.gohtml")
	if err != nil {
		t.Fatal(err)
	}
	examples := regexp.MustCompile(`(?s)<pre[^>]*>(.*?)</pre>`).FindAllSubmatch(page, -1)
	if len(examples) != 2 {
		t.Fatalf("found %d examples on the page, want CSV and JSON", len(examples))
	}
	for i, name := range []string{"example.csv", "example.json"} {
		t.Run(name, func(t *testing.T) {
			r := f.postFile(t, user.RoleReadonly, "dryRun=true", name, []byte(html.UnescapeString(string(examples[i][1]))))
			if r.status != http.StatusOK || r.resp.Plan.Refused != 0 || r.resp.Plan.Creates != 3 || !r.resp.Plan.CreatesNamespace {
				t.Errorf("status %d plan %+v, want 3 creates in a new namespace and nothing refused: %s", r.status, r.resp.Plan, r.body)
			}
		})
	}
}

func TestBulkImport_InvalidValuesAreRefusedNamingTheField(t *testing.T) {
	f := newBIFixture(t)
	f.seed(t, "Server", map[string]any{"orbId": f.ns + ":server-V3", "serviceTag": "V3"})
	cases := []struct {
		name string
		rec  map[string]any
		want string
	}{
		{"wrong type", srv("V1", map[string]any{"dataCenter": f.dcLink(), "rackPosition": "seven"}), "rackPosition"},
		{"unknown enum member", map[string]any{"type": "DataCenter", "name": f.ns, "model": "Nope"}, "DataCenterModel"},
		{"missing required link", map[string]any{"type": "KubernetesNode", "name": "V3", "server": map[string]any{"type": "Server", "serviceTag": "V3"}}, "cluster is required"},
		{"unknown field", srv("V4", map[string]any{"dataCenter": f.dcLink(), "colour": "red"}), "colour"},
		{"field orbital stamps", srv("V5", map[string]any{"dataCenter": f.dcLink(), "version": 3}), "version"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := f.post(t, user.RoleReadonly, "dryRun=true", tc.rec)
			if e := entry(t, r, 0); e.Action != "refused" || !strings.Contains(e.Reason, tc.want) {
				t.Errorf("got %s %q, want refused naming %s", e.Action, e.Reason, tc.want)
			}
		})
	}
}

func TestBulkImport_MoreThan5000RecordsIsRefusedWhole(t *testing.T) {
	f := newBIFixture(t)
	recs := make([]map[string]any, bulkImportMaxRecords+1)
	for i := range recs {
		recs[i] = srv(fmt.Sprintf("X%05d", i), map[string]any{"dataCenter": f.dcLink()})
	}
	if r := f.post(t, user.RoleReadonly, "dryRun=true", recs...); r.status != http.StatusBadRequest {
		t.Errorf("status %d, want 400", r.status)
	}
}

// ── Confirm ─────────────────────────────────────────────────────────────────

func TestBulkImport_ConfirmWithARefusedRecordWritesNothing(t *testing.T) {
	f := newBIFixture(t)
	r := f.post(t, user.RoleDev, "",
		srv("OK1", map[string]any{"dataCenter": f.dcLink()}),
		srv("BAD1", map[string]any{"dataCenter": f.dcLink(), "rackPosition": "x"}),
	)
	if r.status != http.StatusUnprocessableEntity || r.resp.Plan.Refused != 1 {
		t.Fatalf("status %d refused %d, want 422 with the plan", r.status, r.resp.Plan.Refused)
	}
	if f.exists(t, f.ns+":server-OK1") {
		t.Error("a confirm with a refused record wrote the good one")
	}
}

func TestBulkImport_ConfirmWithNothingToDoWritesNothingAndOpensNoChangeRequest(t *testing.T) {
	f := newBIFixture(t)
	f.seed(t, "Server", map[string]any{"orbId": f.ns + ":server-U1", "serviceTag": "U1", "hostname": "h"})
	r := f.post(t, user.RoleDev, "propose=true", srv("U1", map[string]any{"hostname": "h"}))
	if r.status != http.StatusOK || r.resp.Written != 0 || r.resp.ChangeRequest != "" {
		t.Errorf("status %d written %d cr %q, want 200 with nothing written or opened", r.status, r.resp.Written, r.resp.ChangeRequest)
	}
	if v := f.server(t, "U1")["version"]; v != float64(1) {
		t.Errorf("version = %v, want 1 — a no-op import wrote", v)
	}
}

func TestBulkImport_ConfirmWritesEveryCreateAndUpdate(t *testing.T) {
	f := newBIFixture(t)
	f.seed(t, "Server", map[string]any{"orbId": f.ns + ":server-W0", "serviceTag": "W0", "hostname": "old"})
	r := f.post(t, user.RoleDev, "",
		srv("W1", map[string]any{"dataCenter": f.dcLink()}),
		srv("W2", map[string]any{"dataCenter": f.dcLink()}),
		srv("W0", map[string]any{"hostname": "new"}),
	)
	if r.status != http.StatusOK || r.resp.Written != 3 {
		t.Fatalf("status %d written %d: %s", r.status, r.resp.Written, r.body)
	}
	if !f.exists(t, f.ns+":server-W1") || !f.exists(t, f.ns+":server-W2") || f.server(t, "W0")["hostname"] != "new" {
		t.Error("confirm did not write every create and update")
	}
}

func TestBulkImport_PolicyCoveredConfirmIsRefusedUnlessTheRoleMayBypass(t *testing.T) {
	f := newBIFixture(t)
	if _, err := f.db.ApprovalPolicy.Create().SetActionType(approval.ActionTypeConfigMutation).
		SetNamespace(f.ns).SetRequiredApprovals(1).SetBypassRoles([]string{string(user.RoleAdmin)}).
		Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := f.post(t, user.RoleDev, "", srv("G1", map[string]any{"dataCenter": f.dcLink()}))
	if r.status != http.StatusForbidden || !strings.Contains(r.body, CodeApprovalRequired) {
		t.Fatalf("dev confirm: status %d %s, want 403 APPROVAL_REQUIRED", r.status, r.body)
	}
	if f.exists(t, f.ns+":server-G1") {
		t.Fatal("a refused confirm wrote")
	}
	r = f.post(t, user.RoleAdmin, "", srv("G1", map[string]any{"dataCenter": f.dcLink()}))
	if r.status != http.StatusOK || r.resp.BypassedPolicy == "" {
		t.Fatalf("admin confirm: status %d bypassed %q, want 200 recorded as privileged", r.status, r.resp.BypassedPolicy)
	}
	ev := biAuditEvents(t, f, f.ns+":server-G1")
	if len(ev) != 1 || ev[0].Details["privileged"] != true {
		t.Errorf("audit = %+v, want one event marked privileged", ev)
	}
}

func TestBulkImport_ProposeOpensOneChangeRequestAndWritesNothing(t *testing.T) {
	f := newBIFixture(t)
	r := f.post(t, user.RoleDev, "propose=true",
		srv("C1", map[string]any{"dataCenter": f.dcLink()}),
		srv("C2", map[string]any{"dataCenter": f.dcLink()}),
	)
	if r.status != http.StatusCreated || r.resp.ChangeRequest == "" {
		t.Fatalf("status %d cr %q: %s", r.status, r.resp.ChangeRequest, r.body)
	}
	if f.exists(t, f.ns+":server-C1") {
		t.Fatal("propose wrote before the change request merged")
	}
	crs, err := f.db.ApprovalRequest.Query().All(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var cr *ent.ApprovalRequest
	for _, c := range crs {
		if crHumanID(c) == r.resp.ChangeRequest {
			cr = c
		}
	}
	if cr == nil {
		t.Fatalf("change request %s not found", r.resp.ChangeRequest)
	}
	if _, err := f.crh.Merge(context.Background(), cr.ID, "importer@test.com", user.RoleDev, false, ""); err != nil {
		t.Fatalf("merge: %v", err)
	}
	if !f.exists(t, f.ns+":server-C1") || !f.exists(t, f.ns+":server-C2") {
		t.Error("merging the proposed import did not write both records")
	}

	SetChangeControlEnabled(false)
	defer SetChangeControlEnabled(true)
	if r := f.post(t, user.RoleDev, "propose=true", srv("C3", map[string]any{"dataCenter": f.dcLink()})); r.status != http.StatusBadRequest {
		t.Errorf("propose with change control off: status %d, want 400", r.status)
	}
}

func TestBulkImport_ARecordChangedAfterItWasReadWritesNothing(t *testing.T) {
	f := newBIFixture(t)
	f.seed(t, "Server", map[string]any{"orbId": f.ns + ":server-M1", "serviceTag": "M1", "hostname": "h"})
	_, err := f.gql.writeBatch(context.Background(), batchRequest{Actor: "t", Gate: gateExempt, Items: []batchItem{
		{Create: true, Type: "Server", OrbID: f.ns + ":server-M2", Scalars: map[string]any{"serviceTag": "M2"},
			Links: map[string][]string{"dataCenter": {f.dc()}}},
		{Type: "Server", OrbID: f.ns + ":server-M1", Version: 7, Scalars: map[string]any{"hostname": "moved"}},
	}})
	var pe *preflightError
	if !errors.As(err, &pe) || pe.Status != http.StatusConflict || !strings.Contains(pe.Message, f.ns+":server-M1") {
		t.Fatalf("err = %v, want 409 naming %s:server-M1", err, f.ns)
	}
	if f.exists(t, f.ns+":server-M2") || f.server(t, "M1")["hostname"] != "h" {
		t.Error("a refused batch wrote part of itself")
	}
}

func TestBulkImport_AFailurePartWayLeavesNothingWritten(t *testing.T) {
	f := newBIFixture(t)
	_, err := f.gql.writeBatch(context.Background(), batchRequest{Actor: "t", Gate: gateExempt, Items: []batchItem{
		{Create: true, Type: "Server", OrbID: f.ns + ":server-F1", Scalars: map[string]any{"serviceTag": "F1"},
			Links: map[string][]string{"dataCenter": {f.dc()}}},
		{Create: true, Type: "Server", OrbID: f.ns + ":server-F2", Scalars: map[string]any{"serviceTag": "F2", "rackPosition": "oops"},
			Links: map[string][]string{"dataCenter": {f.dc()}}},
	}})
	if err == nil {
		t.Fatal("a batch DGraph refuses reported success")
	}
	if f.exists(t, f.ns+":server-F1") {
		t.Error("the first record of a failed batch was written")
	}
}

func TestBulkImport_WrittenRecordsAreStampedAndAudited(t *testing.T) {
	f := newBIFixture(t)
	f.seed(t, "Server", map[string]any{"orbId": f.ns + ":server-A0", "serviceTag": "A0", "hostname": "old"})
	r := f.post(t, user.RoleDev, "",
		srv("A1", map[string]any{"dataCenter": f.dcLink()}),
		srv("A0", map[string]any{"hostname": "new"}),
	)
	if r.status != http.StatusOK {
		t.Fatalf("status %d: %s", r.status, r.body)
	}
	s := f.server(t, "A1")
	for _, k := range []string{"createdBy", "createdAt", "updatedBy", "updatedAt"} {
		if s[k] == nil || s[k] == "" {
			t.Errorf("created record has no %s", k)
		}
	}
	if s["version"] != float64(1) || s["createdBy"] != "importer@test.com" {
		t.Errorf("created record version=%v createdBy=%v", s["version"], s["createdBy"])
	}
	if v := f.server(t, "A0")["version"]; v != float64(2) {
		t.Errorf("updated record version = %v, want 2", v)
	}

	ev := biAuditEvents(t, f, f.ns+":server-A0")
	if len(ev) != 1 || ev[0].Actor != "importer@test.com" || len(ev[0].Operations) != 1 || ev[0].Operations[0] != "updateServer" {
		t.Fatalf("update audit = %+v, want one updateServer event by the importer", ev)
	}
	if len(ev[0].Changes) != 1 || ev[0].Changes[0].Field != "hostname" {
		t.Errorf("update audit changes = %+v, want hostname", ev[0].Changes)
	}
	if ev[0].Details["privileged"] != nil {
		t.Error("an ordinary import is marked privileged")
	}
	if ev := biAuditEvents(t, f, f.ns+":server-A1"); len(ev) != 1 || ev[0].Operations[0] != "addServer" {
		t.Errorf("create audit = %+v, want one addServer event", ev)
	}
}

func TestBulkImport_CreatesAClustersNodesAndBackupRecords(t *testing.T) {
	f := newBIFixture(t)
	f.seed(t, "Server", map[string]any{"orbId": f.ns + ":server-K1", "serviceTag": "K1"})
	cluster := map[string]any{"type": "EksaKubernetesCluster", "name": "demo"}
	backup := map[string]any{"type": "ClusterBackup", "cluster": cluster}
	r := f.post(t, user.RoleDev, "",
		map[string]any{"type": "EksaKubernetesCluster", "name": "demo", "clusterType": "management", "dataCenter": f.dcLink()},
		map[string]any{"type": "ClusterBackup", "cluster": cluster},
		map[string]any{"type": "EtcdBackup", "clusterBackupEtcd": backup, "schedule": "0 */6 * * *", "enabled": true},
		map[string]any{"type": "KubernetesNode", "name": "demo-cp-1", "role": "control_plane", "cluster": cluster,
			"server": map[string]any{"type": "Server", "serviceTag": "K1"}},
	)
	if r.status != http.StatusOK || r.resp.Written != 4 {
		t.Fatalf("status %d written %d: %s", r.status, r.resp.Written, r.body)
	}
	data := f.query(t, fmt.Sprintf(`{ c: getEksaKubernetesCluster(orbId: %q) { backup { orbId etcd { orbId schedule } } nodes { orbId server { orbId } } }
		s: getServer(orbId: %q) { kubernetesNodes { orbId } } }`, f.ns+":demo", f.ns+":server-K1"))
	c := fmt.Sprint(data["c"])
	for _, want := range []string{f.ns + ":demo-backup", f.ns + ":demo-etcd-backup", f.ns + ":demo-cp-1", f.ns + ":server-K1"} {
		if !strings.Contains(c, want) {
			t.Errorf("cluster = %s, want it to reach %s", c, want)
		}
	}
	if !strings.Contains(fmt.Sprint(data["s"]), f.ns+":demo-cp-1") {
		t.Errorf("server.kubernetesNodes = %v, want the node", data["s"])
	}
}

func TestBulkImport_MissingFieldsAreKeptNullClearsAndNothingIsDeleted(t *testing.T) {
	f := newBIFixture(t)
	f.seed(t, "Server", map[string]any{"orbId": f.ns + ":server-D1", "serviceTag": "D1", "hostname": "keep", "serialNumber": "SN1"})
	f.seed(t, "Server", map[string]any{"orbId": f.ns + ":server-D2", "serviceTag": "D2"})
	r := f.post(t, user.RoleDev, "", srv("D1", map[string]any{"serialNumber": nil}))
	if r.status != http.StatusOK || r.resp.Written != 1 {
		t.Fatalf("status %d written %d: %s", r.status, r.resp.Written, r.body)
	}
	s := f.server(t, "D1")
	if s["hostname"] != "keep" || s["serialNumber"] != nil {
		t.Errorf("hostname=%v serialNumber=%v, want keep and cleared", s["hostname"], s["serialNumber"])
	}
	if !f.exists(t, f.ns+":server-D2") {
		t.Error("a record missing from the import was deleted")
	}
}

func TestBulkImport_RerunningAnAppliedImportPlansEverythingUnchanged(t *testing.T) {
	f := newBIFixture(t)
	recs := []map[string]any{
		{"type": "Rack", "name": "R1", "dataCenter": f.dcLink()},
		srv("Z1", map[string]any{"dataCenter": f.dcLink(), "hostname": "z", "rackPosition": 7,
			"rack": map[string]any{"type": "Rack", "name": "R1"}}),
	}
	if r := f.post(t, user.RoleDev, "", recs...); r.status != http.StatusOK {
		t.Fatalf("first run: status %d: %s", r.status, r.body)
	}
	r := f.post(t, user.RoleReadonly, "dryRun=true", recs...)
	if r.resp.Plan.Unchanged != 2 {
		t.Errorf("second plan = %+v, want both records unchanged", r.resp.Plan.Records)
	}
}

// ── Namespaces ──────────────────────────────────────────────────────────────

func seedFile() []map[string]any {
	return []map[string]any{
		{"type": "DataCenter", "name": "east-dc"},
		{"type": "Rack", "name": "R1"},
		srv("S1", map[string]any{"rack": map[string]any{"type": "Rack", "name": "R1"}}),
	}
}

func TestBulkImport_ANewNamespaceIsCreatedWithItsRecordsInOneTransaction(t *testing.T) {
	f := newEmptyBIFixture(t)
	r := f.post(t, user.RoleDev, "", seedFile()...)
	if r.status != http.StatusOK || r.resp.Written != 3 {
		t.Fatalf("status %d written %d: %s", r.status, r.resp.Written, r.body)
	}
	if !f.namespaceExists(t) {
		t.Error("the import did not create the namespace")
	}
	for _, id := range []string{f.ns + ":datacenter-east-dc", f.ns + ":rack-R1", f.ns + ":server-S1"} {
		if !f.exists(t, id) {
			t.Errorf("%s was not written", id)
		}
	}
}

func TestBulkImport_ARefusedOrFailedImportLeavesNoNamespaceBehind(t *testing.T) {
	f := newEmptyBIFixture(t)
	r := f.post(t, user.RoleDev, "", append(seedFile(), srv("S2", map[string]any{"rackPosition": "seven"}))...)
	if r.status != http.StatusUnprocessableEntity {
		t.Fatalf("refused import: status %d, want 422: %s", r.status, r.body)
	}
	if f.namespaceExists(t) {
		t.Error("a refused import created the namespace")
	}

	// A batch whose guard fails at write time: a record it creates already exists.
	f.seed(t, "DataCenter", map[string]any{"orbId": f.ns + ":datacenter-taken", "name": "taken"})
	_, err := f.gql.writeBatch(context.Background(), batchRequest{Actor: "t", Gate: gateExempt, Namespace: f.ns, Items: []batchItem{
		{Create: true, Type: "DataCenter", OrbID: f.ns + ":datacenter-taken", Scalars: map[string]any{"name": "taken"}},
	}})
	if err == nil {
		t.Fatal("a batch whose guard failed reported success")
	}
	if f.namespaceExists(t) {
		t.Error("a batch that wrote nothing created the namespace")
	}
}

func TestBulkImport_ThePlanSaysWhetherTheImportCreatesTheNamespace(t *testing.T) {
	f := newEmptyBIFixture(t)
	r := f.post(t, user.RoleReadonly, "dryRun=true", seedFile()...)
	if r.status != http.StatusOK || !r.resp.Plan.CreatesNamespace {
		t.Errorf("new namespace: status %d createsNamespace %v, want 200 and true: %s", r.status, r.resp.Plan.CreatesNamespace, r.body)
	}
	if f.namespaceExists(t) {
		t.Error("a dry run created the namespace")
	}

	existing := newBIFixture(t)
	if r := existing.post(t, user.RoleReadonly, "dryRun=true", srv("P1", nil)); r.resp.Plan.CreatesNamespace {
		t.Errorf("existing namespace: createsNamespace true: %s", r.body)
	}
}

func TestBulkImport_ANewNamespaceNameMustFollowTheConvention(t *testing.T) {
	for _, name := range []string{"East", "east_dc", "-east", "east-", "east.dc", strings.Repeat("a", 64)} {
		t.Run(name, func(t *testing.T) {
			f := newEmptyBIFixture(t)
			f.ns = name
			r := f.post(t, user.RoleReadonly, "dryRun=true", seedFile()...)
			if r.status != http.StatusBadRequest || !strings.Contains(r.body, "not a valid name for a new namespace") {
				t.Errorf("status %d, want 400 naming the rule: %s", r.status, r.body)
			}
		})
	}

	// An existing namespace keeps working even where it predates the convention.
	f := newEmptyBIFixture(t)
	f.ns = "bi_" + strings.TrimPrefix(f.ns, "bi")
	t.Cleanup(func() { deleteNamespaceNodes(f.ns) })
	f.seed(t, "DataCenter", map[string]any{"orbId": f.dc(), "name": f.ns})
	if r := f.post(t, user.RoleReadonly, "dryRun=true", srv("E1", nil)); r.status != http.StatusOK {
		t.Errorf("existing namespace %s: status %d, want 200: %s", f.ns, r.status, r.body)
	}
}

func TestBulkImport_CreatingANamespaceIsAuditedAndReadBackByNamespace(t *testing.T) {
	f := newEmptyBIFixture(t)
	if r := f.post(t, user.RoleDev, "", seedFile()...); r.status != http.StatusOK {
		t.Fatalf("status %d: %s", r.status, r.body)
	}
	created := func() []biAuditEvent {
		var out []biAuditEvent
		for _, e := range biAuditLog(t, f, "namespace="+f.ns) {
			if slices.Contains(e.Operations, "addNamespace") {
				out = append(out, e)
			}
		}
		return out
	}
	got := created()
	if len(got) != 1 || got[0].Actor != "importer@test.com" || !slices.Contains(got[0].Operations, "addDataCenter") {
		t.Fatalf("namespace creation events = %+v, want one, by importer@test.com, with the data center", got)
	}

	// Importing into the namespace once it exists records no creation.
	if r := f.post(t, user.RoleDev, "", srv("S9", nil)); r.status != http.StatusOK {
		t.Fatalf("second import: status %d: %s", r.status, r.body)
	}
	if n := len(created()); n != 1 {
		t.Errorf("%d namespace creation events after a second import, want still 1", n)
	}
}

func TestBulkImport_AChangeRequestForANewNamespaceCreatesItOnMerge(t *testing.T) {
	f := newEmptyBIFixture(t)
	r := f.post(t, user.RoleDev, "propose=true", seedFile()...)
	if r.status != http.StatusCreated {
		t.Fatalf("status %d: %s", r.status, r.body)
	}
	if f.namespaceExists(t) {
		t.Fatal("proposing created the namespace before the merge")
	}
	crs, err := f.db.ApprovalRequest.Query().All(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range crs {
		if crHumanID(c) != r.resp.ChangeRequest {
			continue
		}
		if _, err := f.crh.Merge(context.Background(), c.ID, "importer@test.com", user.RoleDev, false, ""); err != nil {
			t.Fatalf("merge: %v", err)
		}
	}
	if !f.namespaceExists(t) || !f.exists(t, f.ns+":server-S1") {
		t.Error("merging the change request did not create the namespace and its records")
	}
}

func TestBulkImport_ASeedFileLinksItsRecordsToTheDataCenterItCreates(t *testing.T) {
	f := newEmptyBIFixture(t)
	if r := f.post(t, user.RoleDev, "", seedFile()...); r.status != http.StatusOK {
		t.Fatalf("status %d: %s", r.status, r.body)
	}
	data := f.query(t, fmt.Sprintf(`{ d: getDataCenter(orbId: %q) { servers { orbId } racks { orbId } } }`, f.ns+":datacenter-east-dc"))
	if d := fmt.Sprint(data["d"]); !strings.Contains(d, f.ns+":server-S1") || !strings.Contains(d, f.ns+":rack-R1") {
		t.Errorf("dataCenter = %v, want it to list the server and the rack", d)
	}
}

func TestBulkImport_ASecondDataCenterInANamespaceIsRefused(t *testing.T) {
	f := newBIFixture(t)
	r := f.post(t, user.RoleReadonly, "dryRun=true", map[string]any{"type": "DataCenter", "name": "second"})
	if e := entry(t, r, 0); e.Action != "refused" || !strings.Contains(e.Reason, "already holds data center "+f.ns) {
		t.Errorf("stored data center: %s %q, want refused naming %s", e.Action, e.Reason, f.ns)
	}

	empty := newEmptyBIFixture(t)
	r = empty.post(t, user.RoleReadonly, "dryRun=true",
		map[string]any{"type": "DataCenter", "name": "one"}, map[string]any{"type": "DataCenter", "name": "two"})
	if e := entry(t, r, 0); e.Action != "create" {
		t.Errorf("first data center in the file: %s %q, want create", e.Action, e.Reason)
	}
	if e := entry(t, r, 1); e.Action != "refused" || !strings.Contains(e.Reason, "record 0 already creates data center one") {
		t.Errorf("second data center in the file: %s %q, want refused naming record 0", e.Action, e.Reason)
	}
}

// ── Merge ───────────────────────────────────────────────────────────────────

func TestCRMerge_WithoutDeletesIsOneTransaction(t *testing.T) {
	f := newBIFixture(t)
	f.seed(t, "Server", map[string]any{"orbId": f.ns + ":server-T1", "serviceTag": "T1", "hostname": "h1"})
	f.seed(t, "Server", map[string]any{"orbId": f.ns + ":server-T2", "serviceTag": "T2", "hostname": "h2"})
	cr, problems, err := f.crh.Create(context.Background(), "author@test.com", "two edits", "", &approval.Changeset{
		Namespace: f.ns,
		Changes: []approval.ChangeItem{
			{OrbID: f.ns + ":server-T1", Op: approval.OpUpdate, Set: map[string]any{"hostname": "n1"}},
			{OrbID: f.ns + ":server-T2", Op: approval.OpUpdate, Set: map[string]any{"rackPosition": 4}},
		},
	})
	if err != nil || len(problems) > 0 {
		t.Fatalf("create: %v %v", err, problems)
	}
	items := []batchItem{
		{Type: "Server", OrbID: f.ns + ":server-T1", Version: 1, Scalars: map[string]any{"hostname": "n1"}},
		{Type: "Server", OrbID: f.ns + ":server-T2", Version: 1, Scalars: map[string]any{"rackPosition": "not-a-number"}},
	}
	if _, err := f.gql.writeBatch(context.Background(), batchRequest{Actor: "t", Gate: gateExempt, Items: items}); err == nil {
		t.Fatal("writeBatch accepted a value DGraph refuses")
	}
	if got := f.server(t, "T1")["hostname"]; got != "h1" {
		t.Errorf("hostname = %v: half a refused batch landed", got)
	}
	if _, err := f.crh.Merge(context.Background(), cr.ID, "author@test.com", user.RoleDev, false, ""); err != nil {
		t.Fatalf("merge: %v", err)
	}
	if f.server(t, "T1")["hostname"] != "n1" || f.server(t, "T2")["rackPosition"] != float64(4) {
		t.Error("the merge did not write both items")
	}
}

type biAuditEvent struct {
	Actor      string         `json:"actor"`
	Operations []string       `json:"operations"`
	Details    map[string]any `json:"details"`
	Changes    []struct {
		Field string `json:"field"`
	} `json:"changes"`
}

// biAuditEvents reads GET /api/v1/audit-log?orbId= — the consumer's path.
func biAuditEvents(t *testing.T, f *biFixture, orbID string) []biAuditEvent {
	t.Helper()
	return biAuditLog(t, f, "orbId="+orbID)
}

func biAuditLog(t *testing.T, f *biFixture, query string) []biAuditEvent {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/audit-log?"+query, nil)
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(req, rec)
	c.Set("user_email", "admin@test.com")
	c.Set("role", string(user.RoleAdmin))
	if err := f.audit.List(c); err != nil {
		t.Fatalf("audit list: %v", err)
	}
	var out struct {
		Events []biAuditEvent `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode audit log: %v (%s)", err, rec.Body.String())
	}
	return out.Events
}

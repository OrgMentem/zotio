// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// Verify PubMed eSummary records map to Zotero journalArticle fields.
func TestPubMedItemFromSummary(t *testing.T) {
	item := pubmedItemFromSummary(map[string]any{
		"title":           "PubMed Title",
		"authors":         []any{map[string]any{"name": "Lovelace A"}},
		"pubdate":         "1843",
		"fulljournalname": "Proceedings of Computation",
		"volume":          "1",
		"issue":           "2",
		"pages":           "3-9",
		"articleids":      []any{map[string]any{"idtype": "doi", "value": "10.1000/pmid"}},
	}, "12345678")

	if item["itemType"] != "journalArticle" || item["title"] != "PubMed Title" {
		t.Fatalf("pubmed item = %v", item)
	}
	if item["DOI"] != "10.1000/pmid" || item["date"] != "1843" {
		t.Errorf("pubmed DOI/date = %v/%v", item["DOI"], item["date"])
	}
	if item["PMID"] != "12345678" {
		t.Errorf("pubmed PMID = %v, want Zotero's own PMID field", item["PMID"])
	}
	if item["extra"] != nil {
		t.Errorf("pubmed extra = %v, want the identifier in its real field, not duplicated in Extra", item["extra"])
	}
	creators, ok := item["creators"].([]map[string]any)
	if !ok || len(creators) != 1 {
		t.Fatalf("creators = %v, want one creator", item["creators"])
	}
	if creators[0]["lastName"] != "Lovelace" || creators[0]["firstName"] != "A" {
		t.Errorf("creator[0] = %v", creators[0])
	}
}

// An item imported by PMID must stay findable by that same PMID, wherever the
// identifier ended up living. The importer writes Zotero's own `PMID` field;
// the desktop connector also migrates a recognized "PMID:" Extra line into
// that field, while older imports and other tools leave the token in Extra.
// The lookup has to accept both, and it accepted only Extra — so a PMID
// import through the default route was unresolvable by its own identifier.
func TestImportedPubMedItemIsFoundByItsOwnPMID(t *testing.T) {
	const pmid = "12345678"

	rowFor := func(t *testing.T, item map[string]any) map[string]any {
		t.Helper()
		encoded, err := json.Marshal(map[string]any{"data": item})
		if err != nil {
			t.Fatalf("encode item: %v", err)
		}
		return map[string]any{"data": string(encoded)}
	}

	native := rowFor(t, pubmedItemFromSummary(map[string]any{"title": "PubMed Title"}, pmid))
	if !findRowMatchesExact(native, findItemsQuery{PMID: pmid}) {
		t.Fatalf("imported item is not findable by --pmid %s", pmid)
	}
	if findRowMatchesExact(native, findItemsQuery{PMID: "1234567"}) {
		t.Errorf("a PMID prefix matched; the identifier must be exact")
	}

	legacy := rowFor(t, map[string]any{"itemType": "journalArticle", "extra": "PMID: " + pmid})
	if !findRowMatchesExact(legacy, findItemsQuery{PMID: pmid}) {
		t.Errorf("an item carrying the legacy Extra token is not findable by --pmid")
	}
	if findRowMatchesExact(legacy, findItemsQuery{PMID: "1234567"}) {
		t.Errorf("a PMID prefix matched the Extra token; it must be exact")
	}
}

// Verify arXiv Atom entries map to Zotero preprint fields.
func TestArxivItemFromEntry(t *testing.T) {
	item := arxivItemFromEntry(arxivEntry{
		Title:     "\n  ArXiv   Title  \n",
		Summary:   "\nAbstract text.\n",
		Published: "2024-01-02T03:04:05Z",
		Authors:   []arxivAuthor{{Name: "Ada Lovelace"}},
		DOI:       "10.48550/arXiv.2401.00001",
	}, "2401.00001")

	if item["itemType"] != "preprint" || item["title"] != "ArXiv Title" {
		t.Fatalf("arxiv item = %v", item)
	}
	if item["abstractNote"] != "Abstract text." || item["date"] != "2024-01-02" {
		t.Errorf("arxiv abstract/date = %v/%v", item["abstractNote"], item["date"])
	}
	if item["DOI"] != "10.48550/arXiv.2401.00001" || item["extra"] != "arXiv: 2401.00001" {
		t.Errorf("arxiv DOI/extra = %v/%v", item["DOI"], item["extra"])
	}
	creators, ok := item["creators"].([]map[string]any)
	if !ok || len(creators) != 1 {
		t.Fatalf("creators = %v, want one creator", item["creators"])
	}
}

// Verify Open Library records map to Zotero book fields.
func TestOpenLibraryItemFromData(t *testing.T) {
	item := openLibraryItemFromData(map[string]any{
		"title":           "Book Title",
		"authors":         []any{map[string]any{"name": "Grace Hopper"}},
		"publish_date":    "1952",
		"publishers":      []any{map[string]any{"name": "Compiler Press"}},
		"number_of_pages": float64(256),
	}, "9781234567897")

	if item["itemType"] != "book" || item["title"] != "Book Title" {
		t.Fatalf("isbn item = %v", item)
	}
	if item["ISBN"] != "9781234567897" || item["publisher"] != "Compiler Press" || item["numPages"] != float64(256) {
		t.Errorf("isbn mapped fields = %v", item)
	}
	creators, ok := item["creators"].([]map[string]any)
	if !ok || len(creators) != 1 {
		t.Fatalf("creators = %v, want one creator", item["creators"])
	}
}

// Smoke-test PubMed import --dry-run against a capped httptest response.
func TestImportPmidDryRun(t *testing.T) {
	allowPrivateMetadataProviderServers(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/esummary.fcgi" || r.URL.Query().Get("id") != "314159" {
			t.Errorf("PubMed request URL = %s", r.URL.String())
		}
		if r.Header.Get("Accept") != "application/json" || r.Header.Get("User-Agent") != "zotio/1.0.0" {
			t.Errorf("PubMed headers Accept=%q User-Agent=%q", r.Header.Get("Accept"), r.Header.Get("User-Agent"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":{"uids":["314159"],"314159":{"uid":"314159","title":"PubMed Dry Title","authors":[{"name":"Curie M"}],"pubdate":"1911","fulljournalname":"Journal of Radium","articleids":[{"idtype":"doi","value":"10.1000/radium"}]}}}`))
	}))
	defer srv.Close()
	withBase(t, &importPubMedBase, srv.URL)

	flags := &rootFlags{asJSON: true, timeout: 5 * time.Second, dryRun: true, maxChanges: -1}
	cmd := newImportPmidCmd(flags)
	cmd.SetArgs([]string{"314159"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("import pmid --dry-run: %v", err)
	}

	env := decodeIdentifierPreview(t, out.Bytes())
	if env.Mode != "preview" || env.PreviewReason != "dry_run" {
		t.Fatalf("mode=%q reason=%q, want preview/dry_run", env.Mode, env.PreviewReason)
	}
	if env.Source != "PubMed (314159)" {
		t.Errorf("source = %q", env.Source)
	}
	if env.Item["itemType"] != "journalArticle" || env.Item["title"] != "PubMed Dry Title" {
		t.Fatalf("pubmed preview = %+v", env.Item)
	}
	if env.Item["DOI"] != "10.1000/radium" || env.Item["date"] != "1911" {
		t.Errorf("pubmed preview DOI/date = %v/%v", env.Item["DOI"], env.Item["date"])
	}
	assertIdentifierDryRunCreator(t, env.Item)
}

// Smoke-test arXiv import --dry-run against a capped httptest response.
func TestImportArxivDryRun(t *testing.T) {
	allowPrivateMetadataProviderServers(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/query" || r.URL.Query().Get("id_list") != "2401.00001" {
			t.Errorf("arXiv request URL = %s", r.URL.String())
		}
		if r.Header.Get("User-Agent") != "zotio/1.0.0" {
			t.Errorf("arXiv User-Agent = %q", r.Header.Get("User-Agent"))
		}
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xmlns:arxiv="http://arxiv.org/schemas/atom">
  <entry>
    <id>http://arxiv.org/abs/2401.00001v1</id>
    <title>ArXiv Dry Title</title>
    <summary>
      Dry abstract.
    </summary>
    <published>2024-01-02T03:04:05Z</published>
    <author><name>Ada Lovelace</name></author>
    <arxiv:doi>10.48550/arXiv.2401.00001</arxiv:doi>
  </entry>
</feed>`))
	}))
	defer srv.Close()
	withBase(t, &importArxivBase, srv.URL)

	flags := &rootFlags{asJSON: true, timeout: 5 * time.Second, dryRun: true, maxChanges: -1}
	cmd := newImportArxivCmd(flags)
	cmd.SetArgs([]string{"2401.00001"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("import arxiv --dry-run: %v", err)
	}

	env := decodeIdentifierPreview(t, out.Bytes())
	if env.Mode != "preview" || env.PreviewReason != "dry_run" {
		t.Fatalf("mode=%q reason=%q, want preview/dry_run", env.Mode, env.PreviewReason)
	}
	if env.Source != "arXiv (2401.00001)" {
		t.Errorf("source = %q", env.Source)
	}
	if env.Item["itemType"] != "preprint" || env.Item["title"] != "ArXiv Dry Title" {
		t.Fatalf("arxiv preview = %+v", env.Item)
	}
	if env.Item["DOI"] != "10.48550/arXiv.2401.00001" || env.Item["date"] != "2024-01-02" {
		t.Errorf("arxiv preview DOI/date = %v/%v", env.Item["DOI"], env.Item["date"])
	}
	assertIdentifierDryRunCreator(t, env.Item)
}

// Smoke-test ISBN import --dry-run against a capped httptest response.
func TestImportIsbnDryRun(t *testing.T) {
	allowPrivateMetadataProviderServers(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/books" || r.URL.Query().Get("bibkeys") != "ISBN:9781234567897" {
			t.Errorf("Open Library request URL = %s", r.URL.String())
		}
		if r.Header.Get("Accept") != "application/json" || r.Header.Get("User-Agent") != "zotio/1.0.0" {
			t.Errorf("Open Library headers Accept=%q User-Agent=%q", r.Header.Get("Accept"), r.Header.Get("User-Agent"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ISBN:9781234567897":{"title":"ISBN Dry Title","authors":[{"name":"Octavia Butler"}],"publish_date":"1979","publishers":[{"name":"Doubleday"}],"number_of_pages":264}}`))
	}))
	defer srv.Close()
	withBase(t, &importOpenLibraryBase, srv.URL)

	flags := &rootFlags{asJSON: true, timeout: 5 * time.Second, dryRun: true, maxChanges: -1}
	cmd := newImportIsbnCmd(flags)
	cmd.SetArgs([]string{"9781234567897"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("import isbn --dry-run: %v", err)
	}

	env := decodeIdentifierPreview(t, out.Bytes())
	if env.Mode != "preview" || env.PreviewReason != "dry_run" {
		t.Fatalf("mode=%q reason=%q, want preview/dry_run", env.Mode, env.PreviewReason)
	}
	if env.Source != "Open Library (9781234567897)" {
		t.Errorf("source = %q", env.Source)
	}
	if env.Item["itemType"] != "book" || env.Item["title"] != "ISBN Dry Title" {
		t.Fatalf("isbn preview = %+v", env.Item)
	}
	if env.Item["ISBN"] != "9781234567897" {
		t.Errorf("isbn preview ISBN = %v", env.Item["ISBN"])
	}
	assertIdentifierDryRunCreator(t, env.Item)
}

// The gate is the point of the fix: none of the one-item creators may write
// without --yes, and --agent only changes formatting, not consent.
func TestSingleItemCreatorsPreviewWithoutWriting(t *testing.T) {
	allowPrivateMetadataProviderServers(t)

	pubmed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":{"uids":["314159"],"314159":{"uid":"314159","title":"Gated PubMed"}}}`))
	}))
	defer pubmed.Close()
	withBase(t, &importPubMedBase, pubmed.URL)

	arxiv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom"><entry><id>http://arxiv.org/abs/2401.00001v1</id><title>Gated ArXiv</title></entry></feed>`))
	}))
	defer arxiv.Close()
	withBase(t, &importArxivBase, arxiv.URL)

	openLibrary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ISBN:9781234567897":{"title":"Gated ISBN"}}`))
	}))
	defer openLibrary.Close()
	withBase(t, &importOpenLibraryBase, openLibrary.URL)

	commands := []struct {
		name string
		new  func(*rootFlags) *cobra.Command
		args []string
	}{
		{name: "import pmid", new: newImportPmidCmd, args: []string{"314159"}},
		{name: "import arxiv", new: newImportArxivCmd, args: []string{"2401.00001"}},
		{name: "import isbn", new: newImportIsbnCmd, args: []string{"9781234567897"}},
		{name: "items new", new: newItemsNewCmd, args: []string{"--item-type", "journalArticle"}},
	}
	modes := []struct {
		name       string
		flags      rootFlags
		wantReason string
	}{
		{name: "bare", flags: rootFlags{asJSON: true, maxChanges: -1}, wantReason: "default"},
		{name: "agent", flags: rootFlags{asJSON: true, agent: true, maxChanges: -1}, wantReason: "default"},
		{name: "dry-run beats yes", flags: rootFlags{asJSON: true, dryRun: true, yes: true, maxChanges: -1}, wantReason: "dry_run"},
	}

	for _, tc := range commands {
		for _, mode := range modes {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				writes := 0
				zotero := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet {
						writes++
					}
					w.Header().Set("Content-Type", "application/json")
					// items new fetches its schema template with GET /items/new.
					_, _ = w.Write([]byte(`{"itemType":"journalArticle","title":"","creators":[],"collections":[]}`))
				}))
				defer zotero.Close()
				t.Setenv("ZOTERO_BASE_URL", zotero.URL+"/users/0")
				t.Setenv("ZOTERO_API_KEY", "gate-test")

				flags := mode.flags
				flags.timeout = 5 * time.Second
				cmd := tc.new(&flags)
				cmd.SilenceErrors, cmd.SilenceUsage = true, true
				var out bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetErr(&bytes.Buffer{})
				cmd.SetArgs(tc.args)
				if err := cmd.Execute(); err != nil {
					t.Fatalf("%s preview: %v", tc.name, err)
				}
				if writes != 0 {
					t.Fatalf("%s issued %d write request(s) without --yes", tc.name, writes)
				}
				env := decodeIdentifierPreview(t, out.Bytes())
				if env.Mode != "preview" || env.PreviewReason != mode.wantReason {
					t.Fatalf("mode=%q reason=%q, want preview/%s", env.Mode, env.PreviewReason, mode.wantReason)
				}
			})
		}
	}
}
func TestIdentifierProvidersRedirectPolicy(t *testing.T) {
	allowPrivateMetadataProviderServers(t)

	type providerCase struct {
		name     string
		base     *string
		path     string
		response string
		fetch    func(*cobra.Command) error
	}
	providers := []providerCase{
		{
			name:     "PubMed",
			base:     &importPubMedBase,
			path:     "/esummary.fcgi",
			response: `{"result":{"123":{"uid":"123","title":"Redirected PubMed"}}}`,
			fetch: func(cmd *cobra.Command) error {
				_, err := fetchPubMedItem(cmd, time.Second, "123")
				return err
			},
		},
		{
			name:     "arXiv",
			base:     &importArxivBase,
			path:     "/query",
			response: `<feed xmlns="http://www.w3.org/2005/Atom"><entry><id>http://arxiv.org/abs/2401.00001v1</id><title>Redirected arXiv</title></entry></feed>`,
			fetch: func(cmd *cobra.Command) error {
				_, err := fetchArxivItem(cmd, time.Second, "2401.00001")
				return err
			},
		},
		{
			name:     "OpenLibrary",
			base:     &importOpenLibraryBase,
			path:     "/api/books",
			response: `{"ISBN:9781234567897":{"title":"Redirected Book"}}`,
			fetch: func(cmd *cobra.Command) error {
				_, err := fetchOpenLibraryItem(cmd, time.Second, "9781234567897")
				return err
			},
		},
	}

	for _, provider := range providers {
		provider := provider
		t.Run(provider.name+"/same-origin", func(t *testing.T) {
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == provider.path {
					http.Redirect(w, r, srv.URL+"/redirected", http.StatusFound)
					return
				}
				if r.URL.Path != "/redirected" {
					t.Errorf("redirected path = %q", r.URL.Path)
				}
				_, _ = w.Write([]byte(provider.response))
			}))
			defer srv.Close()
			withBase(t, provider.base, srv.URL)

			cmd := &cobra.Command{}
			cmd.SetContext(context.Background())
			if err := provider.fetch(cmd); err != nil {
				t.Fatalf("same-origin redirect failed: %v", err)
			}
		})

		for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
			status := status
			t.Run(provider.name+"/cross-origin/"+http.StatusText(status), func(t *testing.T) {
				targetHits := 0
				target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					targetHits++
					_, _ = w.Write([]byte(provider.response))
				}))
				defer target.Close()
				source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, target.URL+"/metadata", status)
				}))
				defer source.Close()
				withBase(t, provider.base, source.URL)

				cmd := &cobra.Command{}
				cmd.SetContext(context.Background())
				if err := provider.fetch(cmd); err == nil {
					t.Fatal("cross-origin redirect succeeded")
				}
				if targetHits != 0 {
					t.Fatalf("cross-origin redirect hit target %d times", targetHits)
				}
			})
		}
	}
}

func allowPrivateMetadataProviderServers(t *testing.T) {
	t.Helper()
	old := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(old) })
}

type identifierPreview struct {
	Mode          string
	PreviewReason string
	Source        string
	Item          map[string]any
}

// decodeIdentifierPreview reads the shared mutation envelope the one-item
// importers emit and pulls out the proposed item and its metadata source.
func decodeIdentifierPreview(t *testing.T, data []byte) identifierPreview {
	t.Helper()
	var env struct {
		Mode          string `json:"mode"`
		PreviewReason string `json:"preview_reason"`
		Result        *any   `json:"result"`
		Plan          struct {
			Operations []struct {
				Changes []struct {
					Field string `json:"field"`
					Add   any    `json:"add"`
				} `json:"changes"`
			} `json:"operations"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatalf("decode %q: %v", string(data), err)
	}
	if env.Result != nil {
		t.Fatalf("preview reported a result: %s", data)
	}
	if len(env.Plan.Operations) == 0 {
		t.Fatalf("no planned operation in %s", data)
	}
	out := identifierPreview{Mode: env.Mode, PreviewReason: env.PreviewReason}
	for _, change := range env.Plan.Operations[0].Changes {
		switch change.Field {
		case "source":
			out.Source, _ = change.Add.(string)
		case "item":
			out.Item, _ = change.Add.(map[string]any)
		}
	}
	if out.Item == nil {
		t.Fatalf("no previewed item in %s", data)
	}
	return out
}

// Assert dry-run JSON preserved at least one mapped Zotero creator.
func assertIdentifierDryRunCreator(t *testing.T, item map[string]any) {
	t.Helper()
	creators, ok := item["creators"].([]any)
	if !ok || len(creators) == 0 {
		t.Fatalf("creators = %v, want at least one creator", item["creators"])
	}
}

// eSummary writes every person as "Surname Initials [Suffix]" and marks group
// authors with authtype CollectiveName.
func TestPubmedCreators(t *testing.T) {
	person := func(last, first string) map[string]any {
		return map[string]any{"creatorType": "author", "lastName": last, "firstName": first}
	}
	single := func(name string) map[string]any {
		return map[string]any{"creatorType": "author", "name": name}
	}
	for _, tc := range []struct {
		name     string
		authtype string
		want     map[string]any
	}{
		{"Smith J", "Author", person("Smith", "J")},
		{"Smith JA", "Author", person("Smith", "JA")},
		{"Smith JAB", "Author", person("Smith", "JAB")},
		{"Smith J Jr", "Author", person("Smith, Jr.", "J")},
		{"Smith RM Sr", "Author", person("Smith, Sr.", "RM")},
		{"Smith JA 3rd", "Author", person("Smith, 3rd", "JA")},
		{"Smith JA 2nd", "Author", person("Smith, 2nd", "JA")},
		{"Smith JA IV", "Author", person("Smith, IV", "JA")},
		{"Smith III", "Author", person("Smith", "III")},
		{"van der Berg JA", "Author", person("van der Berg", "JA")},
		{"De La Cruz M", "Author", person("De La Cruz", "M")},
		{"LI X", "Author", person("LI", "X")},
		{"Xu JP", "Author", person("Xu", "JP")},
		{"Ivanov IuA", "Author", person("Ivanov", "IuA")},
		{"Sorensen BØ", "Author", person("Sorensen", "BØ")},
		{"Sukarno", "Author", single("Sukarno")},
		{"van der Berg", "Author", single("van der Berg")},
		{"COVID-19 Study Group", "CollectiveName", single("COVID-19 Study Group")},
		{"Study Group for HIV", "CollectiveName", single("Study Group for HIV")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := pubmedCreators([]any{map[string]any{"name": tc.name, "authtype": tc.authtype}})
			if len(got) != 1 || !reflect.DeepEqual(got[0], tc.want) {
				t.Errorf("pubmedCreators(%q) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// eSummary keys each record by PMID and repeats it in uid; a record that
// names another article must not be imported under the requested PMID.
func TestFetchPubMedItemRejectsMismatchedUID(t *testing.T) {
	allowPrivateMetadataProviderServers(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"result":{"uids":["1"],"1":{"uid":"2","title":"Another article"}}}`))
	}))
	defer srv.Close()
	withBase(t, &importPubMedBase, srv.URL)

	out, err := runImportValidationCmd(t, newImportPmidCmd, "1")
	if err == nil || ExitCode(err) != 5 || !strings.Contains(err.Error(), `"2"`) {
		t.Fatalf("err = %v (exit %d, %s), want exit 5 naming the returned uid", err, ExitCode(err), out)
	}
}

// arXiv reports a bad id as a feed entry, and the returned entry has to be the
// requested paper in some version.
func TestFetchArxivItemChecksReturnedEntry(t *testing.T) {
	allowPrivateMetadataProviderServers(t)
	const errorEntry = `<id>http://arxiv.org/api/errors#incorrect_id_format_for_2113.00001</id><title>Error</title><summary>incorrect id format for 2113.00001</summary><author><name>arXiv api core</name></author>`
	paper := func(id string) string { return `<id>` + id + `</id><title>Paper</title>` }
	for _, tc := range []struct {
		name     string
		id       string
		status   int
		entry    string
		wantCode int
		wantText string
	}{
		{"error entry", "2113.00001", http.StatusOK, errorEntry, 3, "incorrect id format"},
		{"error entry with HTTP 400", "2113.00001", http.StatusBadRequest, errorEntry, 3, "incorrect id format"},
		{"other paper", "2401.00001", http.StatusOK, paper("http://arxiv.org/abs/2401.00002v1"), 5, "2401.00002"},
		{"entry without id", "2401.00001", http.StatusOK, `<title>Paper</title>`, 5, "2401.00001"},
		{"later version", "2401.00001", http.StatusOK, paper("http://arxiv.org/abs/2401.00001v3"), 0, ""},
		{"requested version", "2401.00001v2", http.StatusOK, paper("http://arxiv.org/abs/2401.00001v2"), 0, ""},
		{"old style", "hep-th/9901001", http.StatusOK, paper("http://arxiv.org/abs/hep-th/9901001v1"), 0, ""},
		{"old style with subject class", "math.GT/0309136", http.StatusOK, paper("http://arxiv.org/abs/math/0309136v1"), 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`<feed xmlns="http://www.w3.org/2005/Atom"><entry>` + tc.entry + `</entry></feed>`))
			}))
			defer srv.Close()
			withBase(t, &importArxivBase, srv.URL)

			out, err := runImportValidationCmd(t, newImportArxivCmd, tc.id)
			if tc.wantCode == 0 {
				if err != nil {
					t.Fatalf("err = %v (%s)", err, out)
				}
				return
			}
			if err == nil || ExitCode(err) != tc.wantCode || !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("err = %v (exit %d), want exit %d mentioning %q", err, ExitCode(err), tc.wantCode, tc.wantText)
			}
		})
	}
}

// NCBI answers some failures with HTTP 200. A throttle must surface as a
// provider error, a missing record as not-found, and neither may reach a
// create.
func TestFetchPubMedItemClassifiesErrorsInOKBody(t *testing.T) {
	allowPrivateMetadataProviderServers(t)
	for _, tc := range []struct {
		name     string
		body     string
		wantCode int
	}{
		{"top-level rate limit", `{"error":"API rate limit exceeded"}`, 7},
		{"per-record rate limit", `{"result":{"1":{"error":"API rate limit exceeded"}}}`, 7},
		{"top-level other error", `{"error":"backend unavailable"}`, 5},
		{"per-record missing document", `{"result":{"uids":["1"],"1":{"uid":"1","error":"cannot get document summary"}}}`, 3},
		{"per-record other error", `{"result":{"uids":["1"],"1":{"uid":"1","error":"temporarily unavailable"}}}`, 5},
		{"record without title", `{"result":{"uids":["1"],"1":{"uid":"1","pubdate":"2000"}}}`, 5},
		{"no result at all", `{"result":{"uids":[]}}`, 3},
		{"normal record", `{"result":{"uids":["1"],"1":{"uid":"1","title":"Real"}}}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					posts++
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			withBase(t, &importPubMedBase, srv.URL)

			out, err := runImportValidationCmd(t, newImportPmidCmd, "1")
			if tc.wantCode == 0 {
				if err != nil {
					t.Fatalf("err = %v (%s)", err, out)
				}
				return
			}
			if err == nil || ExitCode(err) != tc.wantCode {
				t.Fatalf("err = %v (exit %d), want exit %d", err, ExitCode(err), tc.wantCode)
			}
			if posts != 0 {
				t.Fatalf("issued %d write(s), want none", posts)
			}
		})
	}
}

func TestPubmedItemDecodesEscapedMarkup(t *testing.T) {
	item := pubmedItemFromSummary(map[string]any{"title": "Adherent &lt;i&gt;Ex Vivo&lt;/i&gt; Cultures", "fulljournalname": "Cell &amp; Tissue"}, "1")
	if item["title"] != "Adherent <i>Ex Vivo</i> Cultures" || item["publicationTitle"] != "Cell & Tissue" {
		t.Fatalf("item = %v", item)
	}
}

// An id that zotio writes must be one it finds again.
func TestArxivItemDropsTheSubjectClass(t *testing.T) {
	item := arxivItemFromEntry(arxivEntry{Title: "T"}, "math.GT/0309136v2")
	if item["archiveID"] != "arXiv:math/0309136v2" || item["extra"] != "arXiv: math/0309136v2" {
		t.Fatalf("item = %v, want the id without its subject class", item)
	}
}

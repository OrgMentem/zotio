# zotio — feature map

Grouping = backend / data routing. **`*` = added or changed in the write-safety platform work.**
Core architecture: **most reads stay local; edits use the Web API by default**.
Item updates read the version from the write target. `--via local` uses Zotero 10 or later after `zotio auth local`.

```mermaid
flowchart TB
  CLI(["zotio"])

  subgraph DB["Local SQLite mirror - needs sync (READ)"]
    audit["items audit"]
    dupd["items duplicates (detect)"]
    misspdf["items missing-pdf"]
    stale["items stale / unfiled / venues"]
    summ["items summarize = synthesis"]
    taud["tags audit / inventory"]
    stats["library stats"]
    srch["search (local fallback)"]
  end

  subgraph LAPI["Desktop API :23119 - reads with mirror fallback where supported"]
    rlv["reading-list (view)"]
    note["items note-template"]
    iget["items get / list / children / trash"]
    itl["items tags list"]
    cget["collections get / items / list"]
    sget["searches get / list / run"]
    ann["annotations / fulltext / file"]
  end

  subgraph WEB["Library writes - Web API by default for edits; preview unless --yes"]
    icrud["items create / update / delete / trash empty / restore"]
    imove["items move (+ --from / bulk) *"]
    itw["items tags add / remove *"]
    tren["tags rename"]
    tfix["tags audit fix *"]
    enr["items enrich (apply)"]
    dres["items duplicates resolve *"]
    rls["reading-list add / start / done *"]
    smat["searches materialize *"]
    ccrud["collections create / update / delete"]
    imp["import doi / url / file"]
  end

  CON["Desktop connector - eligible personal creates"]
  LOC["Local API - supported edits and creates"]
  icrud -.-> CON
  imp -.-> CON
  WEB -. "supported commands with local permission" .-> LOC

  subgraph EXT["External APIs (READ)"]
    cr["CrossRef"]
    oa["OpenAlex"]
    up["Unpaywall"]
  end

  subgraph LOCAL["Files / desktop / dispatch / diagnostics"]
    bun["collections bundle (from mirror) *"]
    wf["workflow run *"]
    vault["vault sync"]
    open["items open (desktop)"]
    intro["doctor / agent-context / which / version"]
  end

  subgraph GLOB["Global schema endpoints"]
    sch["schema item-types / item-fields / drift"]
  end

  CLI --> DB
  CLI --> LAPI
  CLI --> WEB
  CLI --> LOCAL
  CLI --> GLOB

  enr -. "lookups" .-> EXT
  imp -. "lookups" .-> EXT
  WEB -. "default: desktop reads, Web versions and edits" .-> LAPI
  wf -. "dispatches commands in-process" .-> CLI

  classDef new fill:#d6f5e3,stroke:#0a7,stroke-width:2px,color:#000;
  classDef write fill:#fde2e2,stroke:#c0392b,color:#000;
  classDef read fill:#e6f0fb,stroke:#2c6cb0,color:#000;
  classDef ext fill:#fdf3d8,stroke:#b8860b,color:#000;
  classDef local fill:#eeeeee,stroke:#666666,color:#000;

  class audit,dupd,misspdf,stale,summ,rlv,taud,stats,srch,iget,itl,cget,sget,ann,note read;
  class icrud,tren,enr,ccrud,imp,CON,LOC write;
  class imove,itw,tfix,dres,rls,smat,bun,wf new;
  class cr,oa,up ext;
  class vault,open,intro,sch local;
```

## Legend

| Group | Backend | Direction |
|---|---|---|
| **Local SQLite mirror** | synced `data.db` (`sync` first) | read |
| **Local Zotero API** | `localhost:23119` desktop API (local-store fallback for supported reads) | read; supported writes with local permission |
| **Desktop connector** | eligible new items in personal libraries | write |
| **Zotero Web API** | cloud — default for edits; also used for Web-only reads | read / **write** (preview → `--yes`) |
| **External APIs** | CrossRef / OpenAlex / Unpaywall (+ import services) | read |
| **Files / desktop / dispatch / diagnostics** | files, desktop launch, in-process dispatch, introspection and probes | varies by command |
| **Global schema** | un-prefixed `/itemTypes` etc. | read |

Color coding: **green = new (`*`)**, **red = write**, **blue = read**, **yellow = external**, **grey = utilities and schema**.

**Write-safety platform (`*` + the `WEB` group):** one mutation state machine (`apply = --yes && !--dry-run`,
`--dry-run` wins), split plan/result JSON envelope, write gates (`--max-changes` 500 / 50 under `--agent`,
`--allow-destructive` for destructive operations), `--keys-from` bulk selection, fail-fast bulk by default except for shared batches, and
per-command MCP safety annotations. `--agent` no longer implies `--yes`.

**Validated by:** `gofmt` / `go build` / `go vet` / `go test` (unit tests over `httptest` mock Zotero + real local
SQLite), plus CLI smoke (registration, `workflow run` exit codes, `agent-context`/MCP mirror).

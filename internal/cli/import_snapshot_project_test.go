// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"testing"
)

func TestImportSnapshotWritableProjectionEquality(t *testing.T) {
	for _, tc := range []struct {
		name, desired, target, changedField string
		copy                                bool
	}{
		{"desktop empty fields", `{"itemType":"book","title":"Example"}`, `{"itemType":"book","title":"Example","publisher":"","url":"","DOI":""}`, "", false},
		{"empty creator field", `{"creators":[{"lastName":"A","creatorType":"author"}]}`, `{"creators":[{"firstName":"","lastName":"A","creatorType":"author"}]}`, "", false},
		{"guard and dates", `{"key":"ZZZZZZZZ","version":2,"dateAdded":"earlier","dateModified":"earlier"}`, `{"key":"ZZZZZZZZ","version":15,"dateAdded":"later","dateModified":"later"}`, "", false},
		{"set collections", `{"collections":["ABCD2345","ABCD2346"]}`, `{"collections":["ABCD2346","ABCD2345","ABCD2345"]}`, "", false},
		{"set tags and missing type", `{"tags":[{"tag":"b","type":1},{"tag":"a"}]}`, `{"tags":[{"tag":"a","type":0},{"tag":"b","type":1}]}`, "", false},
		{"changed tag type", `{"tags":[{"tag":"a"}]}`, `{"tags":[{"tag":"a","type":1}]}`, "tags", false},
		{"relation scalar and list", `{"relations":{"dc:relation":"http://example.invalid/a"}}`, `{"relations":{"dc:relation":["http://example.invalid/a"]}}`, "", false},
		{"missing collection parent", `{}`, `{"parentCollection":false}`, "", false},
		{"missing deleted and empty creators", `{}`, `{"deleted":0,"creators":[]}`, "", false},
		{"true deleted equals 1", `{"deleted":1}`, `{"deleted":true}`, "", false},
		{"clear a field", `{}`, `{"publisher":"Before"}`, "publisher", false},
		{"creator order", `{"creators":[{"name":"A"},{"name":"B"}]}`, `{"creators":[{"name":"B"},{"name":"A"}]}`, "creators", false},
		{"condition order", `{"conditions":[{"value":"a"},{"value":"b"}]}`, `{"conditions":[{"value":"b"},{"value":"a"}]}`, "conditions", false},
		{"keep target file bookkeeping", `{"itemType":"attachment","md5":"source","mtime":11,"linkMode":"imported_file"}`, `{"itemType":"attachment","md5":"target","mtime":12,"linkMode":"imported_url"}`, "", false},
		{"annotation position object order", `{"annotationPosition":"{\"pageIndex\":0,\"rects\":[[1,2,3,4]]}"}`, `{"annotationPosition":"{ \"rects\" : [[1,2,3,4]], \"pageIndex\" : 0 }"}`, "", false},
		{"annotation position array order", `{"annotationPosition":"{\"rects\":[[1,2,3,4],[4,5,6,7]]}"}`, `{"annotationPosition":"{\"rects\":[[4,5,6,7],[1,2,3,4]]}"}`, "annotationPosition", false},
		{"carriage return in annotation comment", `{"annotationComment":"states\rof phenomenology"}`, `{"annotationComment":"states of phenomenology"}`, "", false},
		{"regular field whitespace", `{"title":" \u0000Title\t ","extra":"\rExtra ","abstractNote":"\tAbstract\n","place":"Place\r\n"}`, `{"title":"Title","extra":"Extra","abstractNote":"Abstract","place":"Place"}`, "", false},
		{"replace each note control and preserve tabs and newlines", `{"note":"<p>a\u0000b\u000bc\u000cd\r\n\t</p> "}`, `{"note":"<p>a b c d \n\t</p> "}`, "", false},
		{"annotation comment keeps trailing space", `{"annotationComment":"Comment "}`, `{"annotationComment":"Comment"}`, "annotationComment", false},
		{"annotation text keeps trailing space", `{"annotationText":"Text "}`, `{"annotationText":"Text"}`, "annotationText", false},
		{"note keeps trailing space", `{"note":"<p>Text</p> "}`, `{"note":"<p>Text</p>"}`, "note", false},
		{"note HTML stays intact", `{"note":"<p>Text</p>"}`, `{"note":"Text"}`, "note", false},
		{"retain nonbreaking space", `{"title":"\u00a0Text"}`, `{"title":"Text"}`, "title", false},
		{"retain zero-width space", `{"title":"Two\u200bwords"}`, `{"title":"Twowords"}`, "title", false},
		{"retain Unicode line separator", `{"title":"One\u2028Two"}`, `{"title":"One\nTwo"}`, "title", false},
		{"retain decomposed accent", `{"title":"Cafe\u0301"}`, `{"title":"Caf\u00e9"}`, "title", false},
		{"leave unarchived last read alone", `{"itemType":"attachment"}`, `{"itemType":"attachment","lastRead":"2025-02-03"}`, "", false},
		{"restore explicit last read", `{"itemType":"attachment","lastRead":"2024-02-03"}`, `{"itemType":"attachment","lastRead":"2025-02-03"}`, "lastRead", false},
		{"do not update publications on a copy", `{"inPublications":true}`, `{"inPublications":false}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decode := func(s string, version int) snapshotRecord {
				var data map[string]any
				if err := json.Unmarshal([]byte(s), &data); err != nil {
					t.Fatal(err)
				}
				return snapshotRecord{"ZZZZZZZZ", version, data}
			}
			body, changes := projectSnapshotRecord(decode(tc.desired, 2), decode(tc.target, 15), tc.copy, false)
			if tc.changedField == "" {
				if len(changes) != 0 || body != nil {
					t.Errorf("equivalent fields planned an update: %v, %+v", body, changes)
				}
				return
			}
			if len(changes) != 1 || changes[0].Field != tc.changedField || len(body) != 3 || body["version"] != 15 {
				t.Fatalf("wanted one guarded change on %s; body=%v changes=%+v", tc.changedField, body, changes)
			}
			if tc.changedField == "publisher" && (changes[0].Remove != "Before" || changes[0].Add != "" || body["publisher"] != "") {
				t.Errorf("clear not represented as an explicit empty string: %v %+v", body, changes)
			}
		})
	}
}

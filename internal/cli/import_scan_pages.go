// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Reading the first page of a PDF in page order. A paper prints its own DOI on
// its first page and the DOIs of cited works in its reference list, but the
// order of objects in the file says nothing about which page they belong to.

package cli

import (
	"bytes"
	"maps"
	"regexp"
	"slices"
	"strconv"
)

// pdfFile indexes the objects of a PDF held in memory. It follows what the
// first pages need and nothing more: encrypted files, unusual filters and
// damaged page trees read as a file without pages.
type pdfFile struct {
	data []byte
	// bodies holds where each object's text stands, up to the next object in
	// the file; packed holds the objects stored inside object streams, with
	// the position of that stream. The last definition in the file wins, as an
	// incremental update does.
	bodies map[int]pdfExtent
	packed map[int]pdfPacked
	// What may still be decoded, so that a small file cannot expand without
	// end. See allow.
	streams, bytes int
	// links is how many references may still be followed, and arrays the
	// reference arrays already parsed: many objects can name the same one.
	links  int
	arrays map[int][]int
}

type pdfExtent struct{ start, end int }

type pdfPacked struct {
	at   int
	body []byte
}

const (
	pdfMaxDecodedBytes = 64 << 20
	pdfMaxPageDepth    = 64
	// The first two pages need their path in the page tree and their own
	// contents and links; a flat tree lists some thousand pages.
	pdfMaxRefs = 100_000
	// Parsing references costs about this many times as much as copying bytes.
	pdfRefParseCost = 16
)

// allow sets the decoding budget of the next step.
func (f *pdfFile) allow() {
	f.streams, f.bytes, f.links = pdfMaxFlateStreams, pdfMaxDecodedBytes, pdfMaxRefs
}

var (
	pdfRefRE      = regexp.MustCompile(`(\d+)\s+\d+\s+R\b`)
	pdfFirstRefRE = regexp.MustCompile(`^(\d+)\s+\d+\s+R\b`)
	pdfRootRE     = regexp.MustCompile(`/Root\s+(\d+)\s+\d+\s+R\b`)
	pdfObjStmNRE  = regexp.MustCompile(`/N\s+(\d+)`)
	pdfObjStmAtRE = regexp.MustCompile(`/First\s+(\d+)`)
	pdfXMPTypeRE  = regexp.MustCompile(`/Type\s*/Metadata\b`)
	pdfWordRE     = regexp.MustCompile(`[A-Za-z]{3,}`)
)

func indexPDF(data []byte) *pdfFile {
	f := &pdfFile{data: data, bodies: map[int]pdfExtent{}, packed: map[int]pdfPacked{}, arrays: map[int][]int{}}
	last := -1
	keyword := []byte(" obj")
	for at := 0; ; {
		rel := bytes.Index(data[at:], keyword)
		if rel < 0 {
			break
		}
		end := at + rel
		at = end + len(keyword)
		generation := pdfDigitsBefore(data, end)
		if generation == end || generation == 0 || !isPDFSpace(data[generation-1]) {
			continue
		}
		numberEnd := generation - 1
		start := pdfDigitsBefore(data, numberEnd)
		number, err := strconv.Atoi(string(data[start:numberEnd]))
		if err != nil {
			continue
		}
		if previous, ok := f.bodies[last]; ok {
			f.bodies[last] = pdfExtent{previous.start, start}
		}
		f.bodies[number] = pdfExtent{at, len(data)}
		last = number
	}
	f.allow()
	for _, number := range slices.Sorted(maps.Keys(f.bodies)) {
		if dict := f.object(number); bytes.Contains(dict, []byte("/ObjStm")) {
			f.unpack(f.bodies[number].start, dict, f.stream(number))
		}
	}
	return f
}

// pdfDigitsBefore returns the start of the digit run that ends at end.
func pdfDigitsBefore(data []byte, end int) int {
	start := end
	for start > 0 && end-start < 10 && data[start-1] >= '0' && data[start-1] <= '9' {
		start--
	}
	return start
}

func isPDFSpace(c byte) bool {
	return bytes.IndexByte([]byte(pdfWhitespace), c) >= 0
}

// unpack adds the objects of one object stream: a header of "number offset"
// pairs in rising order, then the objects.
func (f *pdfFile) unpack(at int, dict, content []byte) {
	first, count := pdfInt(pdfObjStmAtRE, dict), pdfInt(pdfObjStmNRE, dict)
	if first <= 0 || first > len(content) {
		return
	}
	header := bytes.Fields(content[:first])
	objects := content[first:]
	for i := 0; i+1 < len(header) && i/2 < count; i += 2 {
		number, err := strconv.Atoi(string(header[i]))
		start, startErr := strconv.Atoi(string(header[i+1]))
		if err != nil || startErr != nil || start < 0 || start > len(objects) {
			return
		}
		end := len(objects)
		if i+3 < len(header) {
			next, err := strconv.Atoi(string(header[i+3]))
			if err != nil || next < start || next > end {
				return // overlapping objects are damage, or a trap
			}
			end = next
		}
		if at >= f.packed[number].at {
			f.packed[number] = pdfPacked{at, objects[start:end]}
		}
	}
}

func pdfInt(re *regexp.Regexp, dict []byte) int {
	m := re.FindSubmatch(dict)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(string(m[1]))
	return n
}

// object returns the text of an object, without the payload of a stream.
func (f *pdfFile) object(number int) []byte {
	extent, ok := f.bodies[number]
	if packed, isPacked := f.packed[number]; isPacked && packed.at > extent.start {
		return packed.body
	}
	if !ok {
		return nil
	}
	body := f.data[extent.start:extent.end]
	if end := bytes.Index(body, []byte("endobj")); end >= 0 {
		body = body[:end]
	}
	if at := pdfStreamKeyword(body); at >= 0 {
		body = body[:at]
	}
	return body
}

// pdfStreamKeyword returns the offset of the keyword that opens a stream's
// payload, or -1.
func pdfStreamKeyword(body []byte) int {
	for at := 0; ; {
		rel := bytes.Index(body[at:], []byte("stream"))
		if rel < 0 {
			return -1
		}
		at += rel
		if pdfEndsWithDictClose(body[max(at-pdfDictCloseWindow, 0):at]) {
			return at
		}
		at += len("stream")
	}
}

// read is object under the decoding budget, for objects that others can name
// any number of times.
func (f *pdfFile) read(number int) []byte {
	if f.bytes <= 0 {
		return nil
	}
	body := f.object(number)
	// Finding where a body ends reads all of the object's extent.
	extent := f.bodies[number]
	f.bytes -= max(len(body), extent.end-extent.start)
	return body
}

// stream returns an object's decoded payload, or nil for a filter that carries
// no text and for a payload over the limits.
func (f *pdfFile) stream(number int) []byte {
	extent, ok := f.bodies[number]
	if !ok || f.bytes <= 0 || f.packed[number].at > extent.start {
		return nil // an object stream cannot hold a stream
	}
	dict := f.object(number)
	at := extent.start + len(dict)
	if !bytes.HasPrefix(f.data[at:], []byte("stream")) {
		return nil
	}
	at = pdfPayloadStart(f.data, at+len("stream"))
	end, ok := pdfStreamEnd(f.data, dict, at)
	if !ok {
		end = len(f.data)
	}
	// Finding the end costs as much as reading the payload.
	f.bytes -= end - at
	if !ok || end-at > pdfMaxFlateStreamBytes {
		return nil
	}
	payload := f.data[at:end]
	switch {
	case !bytes.Contains(dict, []byte("/Filter")):
		return payload
	case !bytes.Contains(dict, []byte("FlateDecode")) || bytes.Contains(dict, []byte("ASCII")) || f.streams == 0:
		return nil
	}
	f.streams--
	decoded := inflatePDFStream(payload)
	f.bytes -= len(decoded)
	return decoded
}

// refs returns the objects that key names in dict: one reference, an array of
// them, or a reference to such an array.
func (f *pdfFile) refs(dict []byte, key string) []int {
	value := dict
	for {
		at := bytes.Index(value, []byte(key))
		if at < 0 {
			return nil
		}
		value = value[at+len(key):]
		// "/A" is not the start of "/Annots", and an annotation's own
		// "/Contents (note)" is not the page's.
		if len(value) == 0 || value[0] != '[' && !isPDFSpace(value[0]) {
			continue
		}
		operand := bytes.TrimLeft(value, pdfWhitespace)
		if len(operand) > 0 && operand[0] == '[' {
			return f.followed(f.refArray(operand))
		}
		m := pdfFirstRefRE.FindSubmatch(operand[:min(len(operand), 32)])
		if m == nil {
			continue
		}
		number, _ := strconv.Atoi(string(m[1]))
		numbers, parsed := f.arrays[number]
		if !parsed {
			numbers = f.refArray(bytes.TrimLeft(f.read(number), pdfWhitespace))
			if f.bytes > 0 {
				f.arrays[number] = numbers
			}
		}
		if numbers == nil {
			numbers = []int{number}
		}
		return f.followed(numbers)
	}
}

// followed charges the references a caller is about to follow, and returns none
// once the budget is spent.
func (f *pdfFile) followed(numbers []int) []int {
	if len(numbers) > f.links {
		f.links = 0
		return []int{}
	}
	f.links -= len(numbers)
	return numbers
}

// refArray returns the objects of a reference array, each once, or nil when
// value is not an array.
func (f *pdfFile) refArray(value []byte) []int {
	if len(value) == 0 || value[0] != '[' {
		return nil
	}
	end := bytes.IndexByte(value, ']')
	if end < 0 {
		return nil
	}
	numbers := []int{}
	if f.bytes <= 0 {
		return numbers
	}
	f.bytes -= end * pdfRefParseCost
	seen := map[int]bool{}
	for _, m := range pdfRefRE.FindAllSubmatch(value[:end], -1) {
		if number, err := strconv.Atoi(string(m[1])); err == nil && !seen[number] {
			seen[number] = true
			numbers = append(numbers, number)
		}
	}
	return numbers
}

// pages returns up to limit page objects in reading order.
func (f *pdfFile) pages(limit int) []int {
	roots := pdfRootRE.FindAllSubmatch(f.data, -1)
	if len(roots) == 0 {
		return nil
	}
	root, _ := strconv.Atoi(string(roots[len(roots)-1][1]))
	var pages []int
	seen := map[int]bool{}
	var walk func(node, depth int)
	walk = func(node, depth int) {
		if seen[node] || len(pages) >= limit || depth > pdfMaxPageDepth {
			return
		}
		seen[node] = true
		dict := f.read(node)
		if kids := f.refs(dict, "/Kids"); kids != nil {
			for _, kid := range kids {
				walk(kid, depth+1)
			}
		} else if len(f.refs(dict, "/Contents")) > 0 {
			pages = append(pages, node)
		}
	}
	for _, node := range f.refs(f.read(root), "/Pages") {
		walk(node, 0)
	}
	return pages
}

// pageText joins the literal strings of a page. A text object may continue
// from one content stream to the next.
func (f *pdfFile) pageText(page int) []byte {
	var content []byte
	for _, number := range f.refs(f.read(page), "/Contents") {
		content = append(append(content, f.stream(number)...), '\n')
	}
	return pdfLiteralText(content)
}

// pageLinks returns the link annotations of a page.
func (f *pdfFile) pageLinks(page int) []byte {
	var links []byte
	for _, annotation := range f.refs(f.read(page), "/Annots") {
		dict := f.read(annotation)
		links = append(append(links, dict...), '\n')
		for _, action := range f.refs(dict, "/A") {
			links = append(append(links, f.read(action)...), '\n')
		}
	}
	return links
}

// pdfTextIsReadable reports whether page text holds words rather than nothing
// or the glyph codes of a font with its own encoding. A title page has few.
func pdfTextIsReadable(text []byte) bool {
	const enough = 6
	return len(pdfWordRE.FindAllIndex(text, enough)) == enough
}

// scanMetadata reads what describes the document as a whole: the Info
// dictionary, wherever it is stored, and the XMP packet. raw is the head and
// tail of the file, outside its part between streams.
func (p *pdfDOIPicker) scanMetadata(f *pdfFile, raw, outside []byte) {
	p.scanBytes(outside, pdfDOIRankCrossmark)
	p.scanPacked(f, pdfDOIRankCrossmark)
	f.allow()
	for _, number := range slices.Sorted(maps.Keys(f.bodies)) {
		if pdfXMPTypeRE.Match(f.object(number)) {
			p.scanBytes(f.stream(number), pdfDOIRankCrossmark)
		}
	}
	// The packet of a file too large to index.
	p.scanBytes(raw, pdfDOIRankMetadata)
	if p.own() == "" {
		// Buttons of several articles: a thesis or an issue that contains them.
		*p = pdfDOIPicker{seen: p.seen}
	}
}

func (p *pdfDOIPicker) scanPacked(f *pdfFile, worst int) {
	for _, number := range slices.Sorted(maps.Keys(f.packed)) {
		p.scanBytes(f.packed[number].body, worst)
	}
}

// scanFrontPage looks for the paper's DOI on its first page with text, or on
// the second when the first is only an image. It reports false when the file
// has no readable page tree. Otherwise the answer is final: a paper whose
// first page names no DOI has none that this scan can tell from a cited one.
func (p *pdfDOIPicker) scanFrontPage(f *pdfFile, outside []byte) bool {
	f.allow()
	pages := f.pages(2)
	f.allow()
	for _, page := range pages {
		text := f.pageText(page)
		readable := pdfTextIsReadable(text)
		if start := pdfReferenceListStart(text); start >= 0 {
			text = text[:start]
		}
		p.scanBytes(text, pdfDOIRankBare)
		if !readable && p.own() == "" {
			// A link may name the paper itself, if no other link in the file
			// names another DOI.
			p.scanBytes(f.pageLinks(page), pdfDOIRankLink)
			if p.best != "" {
				p.scanBytes(outside, pdfDOIRankLink)
				p.scanPacked(f, pdfDOIRankLink)
			}
		}
		if readable || p.best != "" {
			break
		}
	}
	return len(pages) > 0
}

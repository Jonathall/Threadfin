package src

import (
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// M31: provider numbers are claimed once; collisions get a free number.
func TestChannelNumberAllocator(t *testing.T) {
	allocator := newChannelNumberAllocator()
	if allocator.reserve("101") {
		t.Fatal("first reserve reported a collision")
	}
	if !allocator.reserve("101.0") {
		t.Fatal("101.0 not detected as the same guide number as 101")
	}
	if id, collision := allocator.claimProviderNumber("101", 1000); !collision || id != "1000" {
		t.Fatalf("duplicate provider number: got %q collision=%v, want 1000/true", id, collision)
	}
	if id, collision := allocator.claimProviderNumber("102", 1000); collision || id != "102" {
		t.Fatalf("free provider number: got %q collision=%v, want 102/false", id, collision)
	}
	if id, collision := allocator.claimProviderNumber("", 1000); collision || id != "1001" {
		t.Fatalf("auto number: got %q collision=%v, want 1001/false", id, collision)
	}
	if id, collision := allocator.claimProviderNumber("abc", 1000); collision || id != "abc" {
		t.Fatalf("non-numeric provider number: got %q collision=%v", id, collision)
	}
	if id, collision := allocator.claimProviderNumber("abc", 1000); !collision || id != "1002" {
		t.Fatalf("duplicate non-numeric number: got %q collision=%v, want 1002/true", id, collision)
	}
}

// M25: URL refresh only for keys unique on both sides.
func TestUniqueURLRewrites(t *testing.T) {
	streams := []M3UChannelStructXEPG{
		{TvgID: "tf1.fr", URL: "http://p/tf1-a"},
		{TvgID: "tf1.fr", URL: "http://p/tf1-b"}, // backup, same tvg-id
		{TvgID: "fr2.fr", URL: "http://p/fr2-new"},
		{TvgID: "", TvgName: "", URL: "http://p/anon"},
		{TvgID: "solo.fr", URL: "http://p/solo"},
	}
	db := map[string]XEPGChannelStruct{
		"x-ID.0": {TvgID: "tf1.fr", URL: "http://p/tf1-a"},
		"x-ID.1": {TvgID: "tf1.fr", URL: "http://p/tf1-b"},
		"x-ID.2": {TvgID: "fr2.fr", URL: "http://p/fr2-old"},
		"x-ID.3": {TvgID: "", TvgName: "", URL: "http://p/anon-old"},
		"x-ID.4": {TvgID: "solo.fr", URL: "http://p/solo-old"},
		"x-ID.5": {TvgID: "solo.fr", URL: "http://p/solo-old-2"},
	}
	rewrites, ambiguous := uniqueURLRewrites(streams, db)
	if rewrites["fr2.fr"] != "http://p/fr2-new" {
		t.Fatalf("unique key not rewritten: %v", rewrites)
	}
	if _, ok := rewrites["tf1.fr"]; ok {
		t.Fatal("backup channels sharing a tvg-id were rewritten onto one URL")
	}
	if _, ok := rewrites[""]; ok {
		t.Fatal("empty key was rewritten")
	}
	if _, ok := rewrites["solo.fr"]; ok {
		t.Fatal("key duplicated in the database was rewritten")
	}
	if ambiguous != 2 {
		t.Fatalf("ambiguous = %d, want 2 (tf1.fr, solo.fr)", ambiguous)
	}
}

// M26: fallback identity survives URL rotation, tvg-id change and
// provider re-add, but never guesses between duplicates.
func TestChannelIdentityIndex(t *testing.T) {
	db := map[string]XEPGChannelStruct{
		"x-ID.0": {XEPG: "x-ID.0", TvgID: "tf1.fr", TvgName: "TF1", GroupTitle: "FR", URL: "http://old/tf1", FileM3UID: "file-a"},
		"x-ID.1": {XEPG: "x-ID.1", TvgID: "dup.fr", TvgName: "Dup", GroupTitle: "FR", URL: "http://old/dup1", FileM3UID: "file-a"},
		"x-ID.2": {XEPG: "x-ID.2", TvgID: "dup.fr", TvgName: "Dup", GroupTitle: "FR", URL: "http://old/dup2", FileM3UID: "file-a"},
		"x-ID.3": {XEPG: "x-ID.3", TvgID: "old-id.fr", TvgName: "Arte", GroupTitle: "FR", URL: "http://p/arte", FileM3UID: "file-a"},
		"x-ID.4": {XEPG: "x-ID.4", TvgID: "", TvgName: "Télé Québec", GroupTitle: "QC", URL: "http://old/tq", FileM3UID: "file-a"},
	}
	streams := []M3UChannelStructXEPG{
		{TvgID: "TF1.fr", TvgName: "TF1", GroupTitle: "FR", URL: "http://new/tf1?token=x", FileM3UID: "file-b"}, // URL rotation + provider re-add + case change
		{TvgID: "dup.fr", TvgName: "Dup", GroupTitle: "FR", URL: "http://new/dup", FileM3UID: "file-b"},
		{TvgID: "new-id.fr", TvgName: "Arte HD", GroupTitle: "FR", URL: "http://p/arte", FileM3UID: "file-b"}, // tvg-id + name change, same URL
		{TvgID: "", TvgName: "tele quebec", GroupTitle: "qc", URL: "http://new/tq", FileM3UID: "file-b"},      // name+group, accents/case folded
		{TvgID: "unknown.fr", TvgName: "Nope", GroupTitle: "FR", URL: "http://new/nope", FileM3UID: "file-b"}, // no match
	}
	index := buildChannelIdentityIndex(db, streams)
	claimed := map[string]bool{}
	inactive := map[string]bool{}

	want := []string{"x-ID.0", "", "x-ID.3", "x-ID.4", ""}
	for i, stream := range streams {
		channel, ok := index.lookup(stream, claimed, inactive)
		if want[i] == "" {
			if ok {
				t.Errorf("stream %d matched %s, want no match", i, channel.XEPG)
			}
			continue
		}
		if !ok || channel.XEPG != want[i] {
			t.Errorf("stream %d matched %q ok=%v, want %s", i, channel.XEPG, ok, want[i])
		}
		claimed[channel.XEPG] = true
	}

	// A claimed channel is never handed to a second stream.
	if _, ok := index.lookup(streams[0], claimed, inactive); ok {
		t.Fatal("claimed channel matched again")
	}
	// A channel whose stored URL is now inactive is not resurrected.
	claimed = map[string]bool{}
	inactive["http://old/tf1"] = true
	if _, ok := index.lookup(streams[0], claimed, inactive); ok {
		t.Fatal("inactive channel matched by fallback identity")
	}
}

// M27: "-" is retried for inactive channels, never forced on active
// ones; lookup folds case/accents but refuses ambiguity.
func TestAutoMappingDecisions(t *testing.T) {
	if !shouldAutoMap(XEPGChannelStruct{XActive: false, XmltvFile: "-", XMapping: "-"}) {
		t.Fatal("inactive channel left at \"-\" is not retried")
	}
	if !shouldAutoMap(XEPGChannelStruct{XActive: false}) {
		t.Fatal("inactive unmapped channel is not auto-mapped")
	}
	if shouldAutoMap(XEPGChannelStruct{XActive: true, XmltvFile: "-", XMapping: "-"}) {
		t.Fatal("active manually-unmapped channel would be auto-mapped")
	}
	if shouldAutoMap(XEPGChannelStruct{XActive: false, XmltvFile: "guide.xml", XMapping: "tf1.fr"}) {
		t.Fatal("inactive manually-mapped channel would be auto-mapped")
	}

	mapping := map[string]interface{}{
		"guide.xml": map[string]interface{}{
			"TF1.fr":        map[string]interface{}{"id": "TF1.fr"},
			"téléquébec.ca": map[string]interface{}{"id": "téléquébec.ca"},
			"dup.fr":        map[string]interface{}{"id": "dup.fr"},
			"DUP.fr":        map[string]interface{}{"id": "DUP.fr"},
		},
	}
	index := buildXMLTVChannelIndex(mapping)
	if file, id, ok := index.lookup("tf1.fr"); !ok || file != "guide.xml" || id != "TF1.fr" {
		t.Fatalf("case-insensitive lookup: %q %q %v", file, id, ok)
	}
	if _, id, ok := index.lookup("telequebec.ca"); !ok || id != "téléquébec.ca" {
		t.Fatalf("accent-insensitive lookup: %q %v", id, ok)
	}
	if _, _, ok := index.lookup("Dup.fr"); ok {
		t.Fatal("ambiguous normalized ID resolved by guessing")
	}
	if _, id, ok := index.lookup("dup.fr"); !ok || id != "dup.fr" {
		t.Fatalf("exact lookup: %q %v", id, ok)
	}
	if _, _, ok := index.lookup(""); ok {
		t.Fatal("empty tvg-id resolved")
	}
}

// M28: the dummy PPV guide never overwrites a real mapping.
func TestShouldApplyDummyPPV(t *testing.T) {
	manual := XEPGChannelStruct{XmltvFile: "guide.xml", XMapping: "ppv.fr"}
	if shouldApplyDummyPPV(manual, true, 1) {
		t.Fatal("manual mapping to a sparse real EPG would be overwritten by dummy")
	}
	if !shouldApplyDummyPPV(XEPGChannelStruct{XmltvFile: "-", XMapping: "-"}, true, 0) {
		t.Fatal("unmapped live channel does not get the dummy guide")
	}
	if !shouldApplyDummyPPV(XEPGChannelStruct{XmltvFile: "Threadfin Dummy", XMapping: "PPV"}, true, 3) {
		t.Fatal("existing dummy mapping not kept")
	}
	if shouldApplyDummyPPV(XEPGChannelStruct{}, false, 0) {
		t.Fatal("non-live channel got the dummy guide")
	}
	if shouldApplyDummyPPV(XEPGChannelStruct{}, true, 10) {
		t.Fatal("live channel with enough programmes got the dummy guide")
	}
}

// M30: declared charsets are honoured; HTML entities and control
// characters no longer reject the whole guide.
func TestParseXMLTVBytesCharsets(t *testing.T) {
	latin1 := []byte("<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?><tv><channel id=\"tq.ca\"><display-name>T\xe9l\xe9 Qu\xe9bec</display-name></channel><programme channel=\"tq.ca\" start=\"20261210120000 -0500\" stop=\"20261210130000 -0500\"><title>Caf\xe9</title></programme></tv>")
	xmltv, err := parseXMLTVBytes(latin1)
	if err != nil {
		t.Fatalf("ISO-8859-1 guide rejected: %v", err)
	}
	if got := xmltv.Channel[0].DisplayName[0].Value; got != "Télé Québec" {
		t.Fatalf("ISO-8859-1 display name mangled: %q", got)
	}
	if got := xmltv.Program[0].Title[0].Value; got != "Café" {
		t.Fatalf("ISO-8859-1 title mangled: %q", got)
	}

	win1252 := []byte("<?xml version=\"1.0\" encoding=\"windows-1252\"?><tv><channel id=\"a\"><display-name>A</display-name></channel><programme channel=\"a\" start=\"20261210120000\" stop=\"20261210130000\"><title>\x93Bonjour\x94 \x80</title></programme></tv>")
	xmltv, err = parseXMLTVBytes(win1252)
	if err != nil {
		t.Fatalf("windows-1252 guide rejected: %v", err)
	}
	if got := xmltv.Program[0].Title[0].Value; got != "“Bonjour” €" {
		t.Fatalf("windows-1252 title mangled: %q", got)
	}

	entities := []byte("<tv><channel id=\"a\"><display-name>A&nbsp;B</display-name></channel><programme channel=\"a\" start=\"20261210120000\" stop=\"20261210130000\"><title>caf&eacute;\x01</title></programme></tv>")
	xmltv, err = parseXMLTVBytes(entities)
	if err != nil {
		t.Fatalf("guide with &nbsp;/control char rejected: %v", err)
	}
	if got := xmltv.Program[0].Title[0].Value; got != "café" {
		t.Fatalf("entity title: %q", got)
	}

	if _, err := parseXMLTVBytes([]byte("<tv><channel")); err == nil {
		t.Fatal("truncated guide accepted")
	}
}

// M24: the gzip output is complete (tail included) and published
// atomically; a missing source leaves the previous .gz untouched.
func TestCompressGZIPFileAtomic(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "guide.xml")
	target := filepath.Join(dir, "guide.xml.gz")
	content := strings.Repeat("<programme>0123456789</programme>\n", 100000) + "</tv>\n"
	if err := os.WriteFile(source, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("previous"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := compressGZIPFileAtomic(source, target); err != nil {
		t.Fatalf("compress: %v", err)
	}
	f, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	decompressed, err := io.ReadAll(gz)
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	if string(decompressed) != content {
		t.Fatalf("decompressed guide differs (len %d vs %d), tail %q", len(decompressed), len(content), decompressed[len(decompressed)-16:])
	}
	if err := compressGZIPFileAtomic(filepath.Join(dir, "missing.xml"), target); err == nil {
		t.Fatal("missing source did not error")
	}
	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) == len("previous") {
		t.Fatal("previous .gz was clobbered by the failed compression")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Fatalf("temporary file left behind: %s", entry.Name())
		}
	}
}

// Minor: dummy length 0 cannot loop forever; slot offsets follow DST.
func TestDummyProgram(t *testing.T) {
	if dummyLengthMinutes("0_Minutes") != 30 || dummyLengthMinutes("-5_Minutes") != 30 || dummyLengthMinutes("PPV") != 30 {
		t.Fatal("invalid dummy lengths do not fall back to 30")
	}
	if dummyLengthMinutes("60_Minutes") != 60 {
		t.Fatal("valid dummy length not parsed")
	}

	channel := XEPGChannelStruct{XMapping: "0_Minutes", XName: "Test"}
	dummy := createDummyProgram(channel)
	if len(dummy.Program) != 4*48 {
		t.Fatalf("0_Minutes produced %d programmes, want %d", len(dummy.Program), 4*48)
	}

	toronto, err := time.LoadLocation("America/Toronto")
	if err != nil {
		t.Skip("tzdata unavailable")
	}
	// DST spring forward in Toronto: 2026-03-08 02:00 -> 03:00.
	slots := dummyProgramSlots(time.Date(2026, 3, 7, 12, 0, 0, 0, toronto), 60)
	var before, after string
	for _, slot := range slots {
		if slot[0].Day() == 7 && slot[0].Hour() == 12 {
			before = slot[0].Format("-0700")
		}
		if slot[0].Day() == 8 && slot[0].Hour() == 12 {
			after = slot[0].Format("-0700")
		}
	}
	if before != "-0500" || after != "-0400" {
		t.Fatalf("dummy slot offsets across DST: before=%q after=%q, want -0500/-0400", before, after)
	}
}

// Minor: live event time extraction skips bare numbers, knows daylight
// abbreviations, and a tomorrow event gets a valid interval + title.
func TestLiveEventStart(t *testing.T) {
	toronto, err := time.LoadLocation("America/Toronto")
	if err != nil {
		t.Skip("tzdata unavailable")
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, toronto)

	start, ok := liveEventStart("ESPN 2: Game 7PM ET", now)
	if !ok || start.Hour() != 19 || start.Day() != 10 {
		t.Fatalf("ESPN 2 case: %v ok=%v, want Dec 10 19:00 Toronto", start, ok)
	}
	start, ok = liveEventStart("PPV Event 8:30 PM EDT", time.Date(2026, 7, 10, 12, 0, 0, 0, toronto))
	if !ok || start.Hour() != 20 || start.Minute() != 30 {
		t.Fatalf("EDT case: %v ok=%v, want 20:30 Toronto", start, ok)
	}
	if _, ok := liveEventStart("ESPN 2", now); ok {
		t.Fatal("bare channel number parsed as a time")
	}
	start, ok = liveEventStart("Event 1/1 12:00 PM", time.Date(2026, 12, 31, 12, 0, 0, 0, toronto))
	if !ok || start.Year() != 2027 || start.Month() != time.January || start.Day() != 1 {
		t.Fatalf("new year case: %v ok=%v, want 2027-01-01", start, ok)
	}

	tomorrow := now.AddDate(0, 0, 1)
	name := "PPV " + tomorrow.Format("1/2") + " 7:00 PM"
	programs := createLiveProgram(XEPGChannelStruct{XName: name, XMapping: "PPV"}, "PPV")
	for _, program := range programs {
		start, okStart := parseProgramTime(program.Start)
		stop, okStop := parseProgramTime(program.Stop)
		if !okStart || !okStop || !stop.After(start) {
			t.Fatalf("invalid live interval %s -> %s", program.Start, program.Stop)
		}
		if len(program.Title) == 0 || program.Title[0].Value == "" {
			t.Fatalf("live programme without title: %+v", program)
		}
	}
}

// M29/minor: getProgramData uses the index, does not mutate the cached
// parse, drops exact duplicates and provably invalid intervals, and
// refuses path traversal in the mapping.
func TestGetProgramData(t *testing.T) {
	savedCache := Data.Cache.XMLTV
	savedFolder := System.Folder.Data
	savedNonASCII := Settings.EnableNonAscii
	defer func() {
		Data.Cache.XMLTV = savedCache
		System.Folder.Data = savedFolder
		Settings.EnableNonAscii = savedNonASCII
	}()
	Settings.EnableNonAscii = false
	System.Folder.Data = "/nonexistent/"

	guide := XMLTV{Program: []*Program{
		{Channel: "tf1.fr", Start: "20261210120000 -0500", Stop: "20261210130000 -0500", Title: []*Title{{Value: "Café"}}},
		{Channel: "tf1.fr", Start: "20261210120000 -0500", Stop: "20261210130000 -0500", Title: []*Title{{Value: "Café"}}},   // exact duplicate
		{Channel: "tf1.fr", Start: "20261210140000 -0500", Stop: "20261210130000 -0500", Title: []*Title{{Value: "Broken"}}}, // stop <= start
		{Channel: "other.fr", Start: "20261210120000 -0500", Stop: "20261210130000 -0500", Title: []*Title{{Value: "Other"}}},
	}}
	buildProgramIndex(&guide)
	// Cache entry must look current for getLocalXMLTV's stat check, so
	// point the mapping at a real file instead.
	dir := t.TempDir()
	System.Folder.Data = dir + "/"
	path := filepath.Join(dir, "guide.xml")
	if err := os.WriteFile(path, []byte("<tv/>"), 0644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	guide.cacheSize = info.Size()
	guide.cacheModTime = info.ModTime()
	Data.Cache.XMLTV = map[string]XMLTV{path: guide}

	channel := XEPGChannelStruct{XmltvFile: "guide.xml", XMapping: "tf1.fr", XChannelID: "101"}
	result, err := getProgramData(channel)
	if err != nil {
		t.Fatalf("getProgramData: %v", err)
	}
	if len(result.Program) != 1 {
		t.Fatalf("got %d programmes, want 1 (duplicate + invalid + other channel removed)", len(result.Program))
	}
	if result.Program[0].Channel != "101" {
		t.Fatalf("programme channel = %q, want 101", result.Program[0].Channel)
	}
	if got := Data.Cache.XMLTV[path].Program[0].Title[0].Value; got != "Café" {
		t.Fatalf("cached title mutated in place: %q", got)
	}

	traversal := XEPGChannelStruct{XmltvFile: "../settings.json", XMapping: "tf1.fr", XChannelID: "101"}
	if _, err := getProgramData(traversal); err == nil {
		t.Fatal("path traversal in XmltvFile accepted")
	}

	unmapped := XEPGChannelStruct{XmltvFile: "-", XMapping: "-", XChannelID: "101"}
	result, err = getProgramData(unmapped)
	if err != nil || len(result.Program) != 0 {
		t.Fatalf("unmapped channel: %d programmes, err %v", len(result.Program), err)
	}
}

// M29: a replaced provider file is re-parsed, not served stale by path.
func TestGetLocalXMLTVCacheInvalidation(t *testing.T) {
	savedCache := Data.Cache.XMLTV
	defer func() { Data.Cache.XMLTV = savedCache }()
	Data.Cache.XMLTV = make(map[string]XMLTV)

	dir := t.TempDir()
	path := filepath.Join(dir, "guide.xml")
	write := func(name string) {
		content := "<tv><channel id=\"a\"><display-name>" + name + "</display-name></channel></tv>"
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("First")
	var first XMLTV
	if err := getLocalXMLTV(path, &first); err != nil {
		t.Fatal(err)
	}
	if first.Channel[0].DisplayName[0].Value != "First" {
		t.Fatalf("first parse: %q", first.Channel[0].DisplayName[0].Value)
	}
	write("SecondLonger")
	var second XMLTV
	if err := getLocalXMLTV(path, &second); err != nil {
		t.Fatal(err)
	}
	if second.Channel[0].DisplayName[0].Value != "SecondLonger" {
		t.Fatalf("stale parse served after file replacement: %q", second.Channel[0].DisplayName[0].Value)
	}
	if len(second.programsByChannel) == 0 && len(second.Program) > 0 {
		t.Fatal("program index not built")
	}
}

func TestNormalizeEPGKey(t *testing.T) {
	if normalizeEPGKey("  Télé   Québec ") != "tele quebec" {
		t.Fatalf("normalize: %q", normalizeEPGKey("  Télé   Québec "))
	}
	if normalizeEPGKey("TF1.fr") != "tf1.fr" {
		t.Fatal("normalize case")
	}
}

// M24 end-to-end: the published guide is complete (closing tag present,
// gzip identical to the XML) and no temporary file is left behind.
func TestCreateXMLTVFilePublishesCompleteGuide(t *testing.T) {
	savedXML, savedGZ := System.File.XML, System.Compressed.GZxml
	savedImagesCache, savedDataFolder := System.Folder.ImagesCache, System.Folder.Data
	savedFiles, savedActive := Data.XMLTV.Files, Data.Streams.Active
	savedChannels, savedCache := Data.XEPG.Channels, Data.Cache.XMLTV
	defer func() {
		System.File.XML, System.Compressed.GZxml = savedXML, savedGZ
		System.Folder.ImagesCache, System.Folder.Data = savedImagesCache, savedDataFolder
		Data.XMLTV.Files, Data.Streams.Active = savedFiles, savedActive
		Data.XEPG.Channels, Data.Cache.XMLTV = savedChannels, savedCache
	}()

	dir := t.TempDir()
	System.File.XML = filepath.Join(dir, "threadfin.xml")
	System.Compressed.GZxml = filepath.Join(dir, "threadfin.xml.gz")
	System.Folder.ImagesCache = dir
	System.Folder.Data = dir + "/"
	Data.XMLTV.Files = []string{"guide.xml"}
	Data.Streams.Active = []interface{}{map[string]interface{}{"name": "x"}}
	Data.Cache.XMLTV = make(map[string]XMLTV)
	Data.XEPG.Channels = map[string]interface{}{
		"x-ID.0": XEPGChannelStruct{
			XEPG: "x-ID.0", XActive: true, XName: "Chaîne Test", TvgName: "Chaîne Test",
			XChannelID: "101", TvgChno: "101", XmltvFile: "Threadfin Dummy", XMapping: "30_Minutes",
		},
		"x-ID.1": XEPGChannelStruct{
			XEPG: "x-ID.1", XActive: true, XName: "", TvgName: "",
			XChannelID: "102", TvgChno: "102", XmltvFile: "Threadfin Dummy", XMapping: "30_Minutes",
		},
	}
	// Previous guide that must survive until the new one is complete.
	if err := os.WriteFile(System.File.XML, []byte("previous guide"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := createXMLTVFile(); err != nil {
		t.Fatalf("createXMLTVFile: %v", err)
	}
	content, err := os.ReadFile(System.File.XML)
	if err != nil {
		t.Fatal(err)
	}
	text := string(content)
	if !strings.HasSuffix(strings.TrimSpace(text), "</tv>") {
		t.Fatalf("guide does not end with </tv>, tail: %q", text[len(text)-64:])
	}
	if !strings.Contains(text, `generator-info-name=`) || strings.Contains(text, "<generator>") {
		t.Fatal("guide root does not use standard XMLTV attributes")
	}
	if !strings.Contains(text, `<channel id="101">`) || strings.Contains(text, `<channel id="102">`) {
		t.Fatal("emitted channel set is wrong (102 has no name and must be omitted with its programmes)")
	}
	if strings.Contains(text, `channel="102"`) {
		t.Fatal("programmes emitted for an omitted channel")
	}

	f, err := os.Open(System.Compressed.GZxml)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	decompressed, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	if string(decompressed) != text {
		t.Fatal("gzip guide differs from the XML guide (truncated compression)")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Fatalf("temporary file left behind: %s", entry.Name())
		}
	}
}

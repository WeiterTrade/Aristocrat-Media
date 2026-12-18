package main

import (
	"html"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Терпимый разбор .nfo: не падает на мусоре, HTML-сущностях и старых кодировках.

var rxCache = map[string]*regexp.Regexp{}

func init() {
	for _, t := range []string{"title", "originaltitle", "sorttitle", "plot", "outline", "tagline", "year", "premiered", "releasedate",
		"rating", "ratings", "value", "mpaa", "runtime", "genre", "country", "studio", "tag", "director", "credits", "actor", "name",
		"role", "set", "trailer", "uniqueid", "imdbid", "tmdbid", "id", "fileinfo"} {
		rxCache[t] = regexp.MustCompile(`(?is)<` + t + `(\s[^>]*)?>(.*?)</` + t + `\s*>`)
	}
}

var (
	rxRoot  = regexp.MustCompile(`(?is)<(?:movie|video|musicvideo|episodedetails)(?:\s[^>]*)?>(.*)`)
	rxEnd   = regexp.MustCompile(`(?is)</(?:movie|video|musicvideo|episodedetails)\s*>`)
	rxCdata = regexp.MustCompile(`(?s)<!\[CDATA\[(.*?)\]\]>`)
	rxBr    = regexp.MustCompile(`(?i)<br\s*/?>`)
	rxTags  = regexp.MustCompile(`<[^>]+>`)
	rxEnc   = regexp.MustCompile(`(?i)encoding\s*=\s*["']([\w-]+)`)
	rxType  = regexp.MustCompile(`(?i)type\s*=\s*["']([^"']+)`)
	rxCom   = regexp.MustCompile(`(?s)<!--.*?-->`)
)

func cleanXML(s string) string {
	s = rxCdata.ReplaceAllString(s, "$1")
	s = html.UnescapeString(s)
	s = rxBr.ReplaceAllString(s, "\n")
	s = rxTags.ReplaceAllString(s, "")
	return strings.TrimSpace(strings.ReplaceAll(s, "\u00a0", " "))
}

func decodeText(b []byte) string {
	if len(b) >= 2 && (b[0] == 0xFF && b[1] == 0xFE || b[0] == 0xFE && b[1] == 0xFF) {
		le := b[0] == 0xFF
		u := make([]uint16, 0, len(b)/2)
		for i := 2; i+1 < len(b); i += 2 {
			if le {
				u = append(u, uint16(b[i])|uint16(b[i+1])<<8)
			} else {
				u = append(u, uint16(b[i+1])|uint16(b[i])<<8)
			}
		}
		return string(utf16.Decode(u))
	}
	s := strings.TrimPrefix(string(b), "\ufeff")
	n := len(s)
	if n > 200 {
		n = 200
	}
	enc := ""
	if m := rxEnc.FindStringSubmatch(s[:n]); m != nil {
		enc = strings.ToLower(m[1])
	}
	if utf8.ValidString(s) && (enc == "" || strings.HasPrefix(enc, "utf")) || utf8.ValidString(s) && enc != "windows-1251" {
		return s
	}
	if utf8.ValidString(s) {
		return s
	}
	return decode1251(b)
}

func decode1251(b []byte) string {
	const hi = "ЂЃ‚ѓ„…†‡€‰Љ‹ЊЌЋЏђ‘’“”•–—\u0098™љ›њќћџ\u00a0ЎўЈ¤Ґ¦§Ё©Є«¬\u00ad®Ї°±Ііґµ¶·ё№є»јЅѕї"
	r := []rune(hi)
	var sb strings.Builder
	for _, c := range b {
		switch {
		case c < 0x80:
			sb.WriteByte(c)
		case c >= 0xC0:
			sb.WriteRune(rune(c) - 0xC0 + 'А')
		default:
			sb.WriteRune(r[c-0x80])
		}
	}
	return sb.String()
}

func parseNFO(b []byte) *Meta {
	text := rxCom.ReplaceAllString(decodeText(b), "")
	m := rxRoot.FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	full := m[1]
	if e := rxEnd.FindAllStringIndex(full, -1); e != nil {
		full = full[:e[len(e)-1][0]]
	}
	top := full
	for _, t := range []string{"actor", "fileinfo", "set", "ratings"} {
		top = rxCache[t].ReplaceAllString(top, "")
	}
	one := func(src string, tags ...string) string {
		for _, t := range tags {
			for _, m := range rxCache[t].FindAllStringSubmatch(src, -1) {
				if v := cleanXML(m[2]); v != "" {
					return v
				}
			}
		}
		return ""
	}
	list := func(tag, seps string) []string {
		var out []string
		for _, m := range rxCache[tag].FindAllStringSubmatch(top, -1) {
			out = append(out, strings.FieldsFunc(cleanXML(m[2]), func(r rune) bool { return strings.ContainsRune(seps, r) })...)
		}
		return uniq(out)
	}
	r := &Meta{
		Title: one(top, "title"), OrigTitle: one(top, "originaltitle"), SortTitle: one(top, "sorttitle"),
		Plot: one(top, "plot", "outline"), Tagline: one(top, "tagline"), MPAA: one(top, "mpaa"),
		Genres: list("genre", "/|;,"), Countries: list("country", "/|;,"), Studios: list("studio", "|;"), Tags: list("tag", "|;"),
		IDs: map[string]string{},
	}
	if d := one(top, "premiered", "releasedate"); len(d) >= 10 {
		r.Premiered = d[:10]
	}
	if y := one(top, "year"); len(y) >= 4 {
		r.Year, _ = strconv.Atoi(y[:4])
	}
	num := func(s string) float64 {
		f, _ := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(s), ",", "."), 64)
		if f < 0 || f > 10 {
			return 0
		}
		return f
	}
	r.Rating = num(one(top, "rating"))
	if r.Rating == 0 {
		if b := rxCache["ratings"].FindStringSubmatch(full); b != nil {
			r.Rating = num(one(b[2], "value"))
		}
	}
	if f := strings.FieldsFunc(one(top, "runtime"), func(c rune) bool { return c < '0' || c > '9' }); len(f) > 0 {
		r.Runtime, _ = strconv.Atoi(f[0])
	}
	seen := map[string]bool{}
	add := func(name, role, typ string) {
		if k := typ + norm(name); name != "" && !seen[k] {
			seen[k] = true
			r.People = append(r.People, Actor{name, role, typ})
		}
	}
	for _, a := range rxCache["actor"].FindAllStringSubmatch(full, -1) {
		add(one(a[2], "name"), one(a[2], "role"), "Actor")
	}
	for _, n := range list("director", "/|;,") {
		add(n, "", "Director")
	}
	for _, n := range list("credits", "/|;,") {
		add(n, "", "Writer")
	}
	for _, s := range rxCache["set"].FindAllStringSubmatch(full, -1) {
		n := one(s[2], "name")
		if n == "" {
			n = cleanXML(s[2])
		}
		r.Sets = append(r.Sets, n)
	}
	r.Sets = uniq(r.Sets)
	for _, t := range rxCache["trailer"].FindAllStringSubmatch(top, -1) {
		u := cleanXML(t[2])
		if i := strings.Index(u, "video_id="); strings.HasPrefix(u, "plugin://") && i > 0 {
			u = "https://www.youtube.com/watch?v=" + u[i+9:]
		}
		if strings.HasPrefix(u, "http") {
			r.Trailers = append(r.Trailers, u)
		}
	}
	for _, u := range rxCache["uniqueid"].FindAllStringSubmatch(top, -1) {
		if t := rxType.FindStringSubmatch(u[1]); t != nil {
			k := t[1]
			switch strings.ToLower(k) {
			case "imdb":
				k = "Imdb"
			case "tmdb":
				k = "Tmdb"
			}
			if v := cleanXML(u[2]); v != "" {
				r.IDs[k] = v
			}
		}
	}
	if v := one(top, "tmdbid"); v != "" {
		r.IDs["Tmdb"] = v
	}
	if v := one(top, "imdbid", "id"); strings.HasPrefix(v, "tt") {
		r.IDs["Imdb"] = v
	}
	return r
}

var (
	rxYear = regexp.MustCompile(`[\(\[\. _](19\d\d|20\d\d)(?:[\)\]\. _]|$)`)
	rxJunk = regexp.MustCompile(`(?i)[\. _\-\[\(](2160p|1080p|720p|480p|4k|uhd|web-?dl|web-?rip|bluray|bdrip|dvdrip|hdrip|x264|x265|h\.?264|h\.?265|hevc|xxx)([\. _\-\]\)]|$)`)
)

func titleFromPath(p string) (string, int) {
	n := baseName(p)
	if i := strings.LastIndexByte(n, '.'); i > 0 {
		n = n[:i]
	}
	year := 0
	cut := len(n)
	if l := rxYear.FindAllStringSubmatchIndex(n, -1); l != nil {
		last := l[len(l)-1]
		if last[0] > 0 {
			year, _ = strconv.Atoi(n[last[2]:last[3]])
			cut = last[0]
		}
	}
	if j := rxJunk.FindStringIndex(n); j != nil && j[0] > 0 && j[0] < cut {
		cut = j[0]
	}
	t := n[:cut]
	if !strings.Contains(t, " ") {
		t = strings.NewReplacer(".", " ", "_", " ").Replace(t)
	}
	if t = strings.Trim(t, " -._[("); t == "" {
		t = n
	}
	return t, year
}

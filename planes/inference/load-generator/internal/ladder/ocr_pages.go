package ladder

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// OCRPagesV1SHA256SumsDigest is the sha256 of the SHA256SUMS file the license
// server wrote when it published the page set ocr-pages/1.0.0 reads: the
// 1,403 PDFs of olmOCR-Bench at commit 54a96a6fb6a2bd3b297e59869491db4d3625b711,
// rendered by planes/inference/load-generator/ocr-pages/render.py and published
// as the OnPrem AI model storage repository onprem-ai--olmOCR-bench--pages-200dpi.
// That SHA256SUMS also lists the set's ATTRIBUTION.txt and .provenance.json:
// not pages, and skipped when the pages are read.
const OCRPagesV1SHA256SumsDigest = "97926d11fd2870d608d69adcd524383521353cad7de8a5afc3b3579f815ff23a"

// sha256SumsFile is the page set's list of every page and its sha256, in the
// format sha256sum writes ("<hex>  <relative path>").
const sha256SumsFile = "SHA256SUMS"

// ocrPage is one page image as a request sends it.
type ocrPage struct {
	// Path is the page's path in the set, "<category>/<name>.jpg".
	Path string
	// Category is the directory the page is in.
	Category string
	// DataURL is the image as an image_url data URL.
	DataURL string
}

// ocrPageSet is every page of a set, in the order a run sends them.
type ocrPageSet struct {
	pages      []ocrPage
	categories []string
}

// loadOCRPages reads the page set from a directory: its SHA256SUMS must have
// the digest the workload pins, and must list exactly `pages` JPEGs, each
// with the sha256 it names. The pages are read once, into memory, and
// shuffled with the workload's seed.
func loadOCRPages(directory, pinnedDigest string, pages int, seed int64) (ocrPageSet, error) {
	sums, err := os.ReadFile(filepath.Join(directory, sha256SumsFile))
	if err != nil {
		return ocrPageSet{}, fmt.Errorf("could not read the page set's %s in %s: %w", sha256SumsFile, directory, err)
	}
	digest := sha256.Sum256(sums)
	if got := hex.EncodeToString(digest[:]); got != pinnedDigest {
		return ocrPageSet{}, fmt.Errorf("the page set in %s has %s with sha256 %s, and this workload reads the set with sha256 %s: "+
			"the pages differ from the ones the workload measures", directory, sha256SumsFile, got, pinnedDigest)
	}
	type listed struct{ sum, relative string }
	var entries []listed
	scanner := bufio.NewScanner(bytes.NewReader(sums))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		sum, relative, found := strings.Cut(line, "  ")
		relative = strings.TrimPrefix(relative, "*")
		if !found || len(sum) != 64 || relative == "" {
			return ocrPageSet{}, fmt.Errorf("the page set's %s has a line that is not \"<sha256>  <path>\": %q", sha256SumsFile, line)
		}
		if !strings.HasSuffix(relative, ".jpg") {
			continue
		}
		if !filepath.IsLocal(relative) {
			return ocrPageSet{}, fmt.Errorf("the page set's %s names %q, a path outside the set", sha256SumsFile, relative)
		}
		entries = append(entries, listed{sum: sum, relative: relative})
	}
	if len(entries) != pages {
		return ocrPageSet{}, fmt.Errorf("the page set's %s lists %d page images, and this workload reads %d", sha256SumsFile, len(entries), pages)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].relative < entries[j].relative })
	set := ocrPageSet{}
	seen := map[string]bool{}
	for _, entry := range entries {
		content, err := os.ReadFile(filepath.Join(directory, entry.relative))
		if err != nil {
			return ocrPageSet{}, fmt.Errorf("could not read the page %s: %w", entry.relative, err)
		}
		sum := sha256.Sum256(content)
		if hex.EncodeToString(sum[:]) != entry.sum {
			return ocrPageSet{}, fmt.Errorf("the page %s does not have the sha256 %s lists for it: the page set is damaged", entry.relative, sha256SumsFile)
		}
		category := path.Dir(filepath.ToSlash(entry.relative))
		if !seen[category] {
			seen[category] = true
			set.categories = append(set.categories, category)
		}
		set.pages = append(set.pages, ocrPage{
			Path:     filepath.ToSlash(entry.relative),
			Category: category,
			DataURL:  "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(content),
		})
	}
	// One order for every run: the sorted paths shuffled with the seed.
	shuffle := rand.New(rand.NewPCG(uint64(seed), 0)) //nolint:gosec // a fixed, documented page order, never a secret
	shuffle.Shuffle(len(set.pages), func(i, j int) { set.pages[i], set.pages[j] = set.pages[j], set.pages[i] })
	return set, nil
}

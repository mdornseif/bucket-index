package main

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"gopkg.in/yaml.v3"
)

type config struct {
	Input         inputConfig `yaml:"input"`
	PublicBaseURL string     `yaml:"public_base_url"`
	Output        outConfig  `yaml:"output"`
}

type inputConfig struct {
	S3 s3Config `yaml:"s3"`
}

type s3Config struct {
	Endpoint  string `yaml:"endpoint"`
	Region    string `yaml:"region"`
	Bucket    string `yaml:"bucket"`
	AccessKey string `yaml:"access_key"`
	SecretKey string `yaml:"secret_key"`
}

type outConfig struct {
	Local            string       `yaml:"local"`
	S3               *s3ConfigRef `yaml:"s3"`               // S3-Ziel fuer Upload (Credentials aus Umgebung)
	Cache            string       `yaml:"cache"`            // YAML-Cache fuer PDF-Metadaten (ETag-basiert)
	PasswordQuestion string       `yaml:"password_question"` // Leer = kein Passwortschutz
	PasswordAnswer   string       `yaml:"password_answer"`
}

type s3ConfigRef struct {
	Endpoint string `yaml:"endpoint"`
	Region   string `yaml:"region"`
	Bucket   string `yaml:"bucket"`
}

type cacheEntry struct {
	ETag   string `yaml:"etag"`
	Title  string `yaml:"title"`
	Author string `yaml:"author"`
	Year   string `yaml:"year"`
}

type metadataCache struct {
	Items map[string]cacheEntry `yaml:"items"`
}

type objectInfo struct {
	Key          string
	Size         int64
	LastModified time.Time
	Title        string
	Author       string
	Year         string
	ETag         string
}

func loadConfig(path string) (*config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config lesen: %w", err)
	}
	var cfg config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("config parsen: %w", err)
	}
	return &cfg, nil
}

func newMinioClient(cfg *config) (*minio.Client, error) {
	s3 := &cfg.Input.S3
	endpoint := strings.TrimPrefix(s3.Endpoint, "https://")
	endpoint = strings.TrimPrefix(endpoint, "http://")
	useSSL := strings.HasPrefix(cfg.Input.S3.Endpoint, "https://")

	accessKey := s3.AccessKey
	secretKey := s3.SecretKey
	if accessKey == "" {
		accessKey = os.Getenv("AWS_ACCESS_KEY_ID")
	}
	if secretKey == "" {
		secretKey = os.Getenv("AWS_SECRET_ACCESS_KEY")
	}

	return minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: useSSL,
		Region: s3.Region,
	})
}

func newMinioClientFromEnv(endpoint, region string) (*minio.Client, error) {
	accessKey := os.Getenv("AWS_ACCESS_KEY_ID")
	secretKey := os.Getenv("AWS_SECRET_ACCESS_KEY")
	if accessKey == "" || secretKey == "" {
		return nil, fmt.Errorf("AWS_ACCESS_KEY_ID und AWS_SECRET_ACCESS_KEY muessen gesetzt sein")
	}
	host := strings.TrimPrefix(endpoint, "https://")
	host = strings.TrimPrefix(host, "http://")
	useSSL := strings.HasPrefix(endpoint, "https://")
	return minio.New(host, &minio.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: useSSL,
		Region: region,
	})
}

func listPrefix(ctx context.Context, mc *minio.Client, bucket, prefix string) (folders []string, files []objectInfo, err error) {
	opts := minio.ListObjectsOptions{
		Prefix:    prefix,
		Recursive: false,
	}
	for obj := range mc.ListObjects(ctx, bucket, opts) {
		if obj.Err != nil {
			return nil, nil, obj.Err
		}
		if obj.Key == prefix {
			continue
		}
		rel := strings.TrimPrefix(obj.Key, prefix)
		if strings.HasSuffix(rel, "/") {
			folders = append(folders, strings.TrimSuffix(rel, "/"))
		} else {
			etag := strings.Trim(obj.ETag, `"`)
			files = append(files, objectInfo{
				Key:          obj.Key,
				Size:         obj.Size,
				LastModified: obj.LastModified,
				ETag:         etag,
			})
		}
	}
	return folders, files, nil
}

func extractPDFMetadata(ctx context.Context, mc *minio.Client, bucket, key string) (title, author, year string, fetchErr error) {
	obj, err := mc.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return "", "", "", fmt.Errorf("s3 get: %w", err)
	}
	defer obj.Close()
	data, err := io.ReadAll(obj)
	if err != nil {
		return "", "", "", fmt.Errorf("read: %w", err)
	}
	conf := model.NewDefaultConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	info, err := api.PDFInfo(bytes.NewReader(data), key, nil, false, conf)
	if err != nil {
		return "", "", "", fmt.Errorf("pdf parse: %w", err)
	}
	if info.CreationDate != "" {
		if y := extractYear(info.CreationDate); y != "" {
			year = y
		}
	}
	if year == "" && info.ModificationDate != "" {
		year = extractYear(info.ModificationDate)
	}
	return info.Title, info.Author, year, nil
}

func loadCache(path string) (*metadataCache, error) {
	if path == "" {
		return &metadataCache{Items: make(map[string]cacheEntry)}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &metadataCache{Items: make(map[string]cacheEntry)}, nil
		}
		return nil, fmt.Errorf("cache lesen: %w", err)
	}
	var c metadataCache
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("cache parsen: %w", err)
	}
	if c.Items == nil {
		c.Items = make(map[string]cacheEntry)
	}
	return &c, nil
}

func saveCache(path string, c *metadataCache) error {
	if path == "" {
		return nil
	}
	data, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("cache marshal: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("cache verzeichnis: %w", err)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		return fmt.Errorf("cache schreiben: %w", err)
	}
	return nil
}

func extractYear(dateStr string) string {
	for _, layout := range []string{
		"2006", "2006-01-02", "20060102",
		"D:20060102150405", "D:20060102150405-07'00'", "D:20060102150405Z",
	} {
		if t, err := time.Parse(layout, dateStr); err == nil {
			return fmt.Sprintf("%d", t.Year())
		}
	}
	if len(dateStr) >= 4 && dateStr[0] == 'D' && dateStr[1] == ':' {
		if y := dateStr[2:6]; len(y) == 4 && y >= "1900" && y <= "2100" {
			return y
		}
	}
	return ""
}

// publicURLFor baut eine korrekt encodierte URL für den Object-Key (Leerzeichen → %20 etc.)
func publicURLFor(publicBaseURL, key string) (string, error) {
	u, err := url.Parse(strings.TrimSuffix(publicBaseURL, "/"))
	if err != nil {
		return "", err
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + "/" + key
	return u.String(), nil
}

func checkPublicURL(publicBaseURL, key string) (statusCode int, err error) {
	reqURL, err := publicURLFor(publicBaseURL, key)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, reqURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

func formatDate(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Format("02.01.2006 15:04")
}

func formatSize(n int64) string {
	if n < 0 {
		return "-"
	}
	if n == 0 {
		return "0"
	}
	const (
		KB = 1024
		MB = KB * 1024
		GB = MB * 1024
	)
	switch {
	case n >= GB:
		return fmt.Sprintf("%.1fG", float64(n)/GB)
	case n >= MB:
		return fmt.Sprintf("%.1fM", float64(n)/MB)
	case n >= KB:
		return fmt.Sprintf("%.1fK", float64(n)/KB)
	default:
		return fmt.Sprintf("%dB", n)
	}
}

func generateIndexHTML(cfg *config, basePath string, folders []string, files []objectInfo) string {
	base := strings.TrimSuffix(cfg.PublicBaseURL, "/")
	title := "Index of /"
	if basePath != "" {
		title = "Index of /" + basePath
	}
	sort.Strings(folders)
	sort.Slice(files, func(i, j int) bool { return files[i].Key < files[j].Key })

	usePass := strings.TrimSpace(cfg.Output.PasswordQuestion) != "" && strings.TrimSpace(cfg.Output.PasswordAnswer) != ""

	var sb strings.Builder
	writeLink := func(href, text string) {
		if usePass {
			sb.WriteString(`<span data-href="`)
			sb.WriteString(html.EscapeString(href))
			sb.WriteString(`">`)
			sb.WriteString(html.EscapeString(text))
			sb.WriteString(`</span>`)
		} else {
			sb.WriteString(`<a href="`)
			sb.WriteString(html.EscapeString(href))
			sb.WriteString(`">`)
			sb.WriteString(html.EscapeString(text))
			sb.WriteString(`</a>`)
		}
	}
	sb.WriteString(`<!DOCTYPE html>
<html lang="de">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>`)
	sb.WriteString(html.EscapeString(title))
		sb.WriteString(`</title>
  <style>
    body { font-family: system-ui, sans-serif; margin: 2em; }
    table { border-collapse: collapse; }
    th, td { text-align: left; padding: 4px 16px 4px 0; }
    th { border-bottom: 2px solid #333; }
    th.sortable { cursor: pointer; user-select: none; }
    th.sortable:hover { text-decoration: underline; }
    td { border-bottom: 1px solid #ccc; }
    .meta { font-size: 0.9em; color: #666; }
    a { color: #0066cc; text-decoration: none; }
    a:hover { text-decoration: underline; }
  </style>
</head>
<body>
  <h1>`)
	sb.WriteString(html.EscapeString(title))
	sb.WriteString(`</h1>
`)
	if usePass {
		sb.WriteString(`  <table data-base-url="`)
		sb.WriteString(html.EscapeString(base))
		sb.WriteString(`">
`)
	} else {
		sb.WriteString(`  <table>
`)
	}
	sb.WriteString(`    <thead><tr><th class="sortable" data-col="0">Jahr</th><th class="sortable" data-col="1">Titel</th><th class="sortable" data-col="2">Autor</th><th class="sortable" data-col="3">Datei</th><th class="sortable" data-col="4">Size</th><th class="sortable" data-col="5">Mtime</th><th class="sortable" data-col="6">ETag</th></tr></thead>
    <tbody>
`)

	if basePath != "" {
		parentPath := path.Dir(strings.TrimSuffix(basePath, "/"))
		parentHref := "/"
		if parentPath != "." {
			parentHref = "/" + parentPath + "/"
		}
		sb.WriteString(`    <tr data-sort-0="" data-sort-1="" data-sort-2="" data-sort-3=".." data-sort-4="0" data-sort-5="0" data-sort-6=""><td colspan="7">`)
		writeLink(parentHref, "../")
		sb.WriteString(`</td></tr>
`)
	}

	for _, name := range folders {
		href := "/" + path.Join(basePath, name) + "/"
		sb.WriteString(`    <tr data-sort-0="" data-sort-1="" data-sort-2="" data-sort-3="`)
		sb.WriteString(html.EscapeString(name + "/"))
		sb.WriteString(`" data-sort-4="0" data-sort-5="0" data-sort-6=""><td colspan="3">-</td><td>`)
		writeLink(href, name+"/")
		sb.WriteString(`</td><td colspan="3">-</td></tr>
`)
	}

	for _, f := range files {
		name := path.Base(f.Key)
		href, _ := publicURLFor(base, f.Key)
		if href == "" {
			href = base + "/" + f.Key
		}
		yearSort := f.Year
		if yearSort == "" {
			yearSort = "0"
		}
		sb.WriteString(`    <tr data-sort-0="`)
		sb.WriteString(html.EscapeString(yearSort))
		sb.WriteString(`" data-sort-1="`)
		sb.WriteString(html.EscapeString(f.Title))
		sb.WriteString(`" data-sort-2="`)
		sb.WriteString(html.EscapeString(f.Author))
		sb.WriteString(`" data-sort-3="`)
		sb.WriteString(html.EscapeString(name))
		sb.WriteString(`" data-sort-4="`)
		sb.WriteString(fmt.Sprintf("%d", f.Size))
		sb.WriteString(`" data-sort-5="`)
		sb.WriteString(fmt.Sprintf("%d", f.LastModified.Unix()))
		sb.WriteString(`" data-sort-6="`)
		sb.WriteString(html.EscapeString(f.ETag))
		sb.WriteString(`"><td>`)
		sb.WriteString(html.EscapeString(f.Year))
		sb.WriteString(`</td><td>`)
		sb.WriteString(html.EscapeString(f.Title))
		sb.WriteString(`</td><td>`)
		sb.WriteString(html.EscapeString(f.Author))
		sb.WriteString(`</td><td>`)
		if usePass {
			writeLink(f.Key, name)
		} else {
			writeLink(href, name)
		}
		sb.WriteString(`</td><td>`)
		sb.WriteString(formatSize(f.Size))
		sb.WriteString(`</td><td>`)
		sb.WriteString(formatDate(f.LastModified))
		sb.WriteString(`</td><td>`)
		sb.WriteString(html.EscapeString(f.ETag))
		sb.WriteString(`</td></tr>
`)
	}

	sb.WriteString(`    </tbody>
  </table>
  <script>
`)
	if usePass {
		sb.WriteString(`(function(){
  var q = `)
		sb.WriteString(fmt.Sprintf("%q", cfg.Output.PasswordQuestion))
		sb.WriteString(`;
  var expect = `)
		sb.WriteString(fmt.Sprintf("%q", strings.TrimSpace(strings.ToLower(cfg.Output.PasswordAnswer))))
		sb.WriteString(`;
  var answer = prompt(q);
  if (answer && answer.trim().toLowerCase() === expect) {
    var baseEl = document.querySelector("table[data-base-url]");
    var baseUrl = baseEl ? baseEl.getAttribute("data-base-url") : "";
    document.querySelectorAll("[data-href]").forEach(function(el){
      var h = el.getAttribute("data-href");
      var href = (h.charAt(0) === "/") ? h : baseUrl + "/" + h.split("/").map(encodeURIComponent).join("/");
      var a = document.createElement("a");
      a.href = href;
      a.textContent = el.textContent;
      el.parentNode.replaceChild(a, el);
    });
  }
})();
`)
	}
	sb.WriteString(`(function(){
  var numericCols = {0:1,4:1,5:1};
  var tbody = document.querySelector("table tbody");
  var headers = document.querySelectorAll("th.sortable[data-col]");
  headers.forEach(function(th){
    th.addEventListener("click", function(){
      var col = parseInt(th.getAttribute("data-col"), 10);
      var rows = Array.prototype.slice.call(tbody.querySelectorAll("tr"));
      var dir = th.getAttribute("data-dir") === "asc" ? -1 : 1;
      th.removeAttribute("data-dir");
      document.querySelectorAll("th[data-dir]").forEach(function(h){ h.removeAttribute("data-dir"); });
      th.setAttribute("data-dir", dir > 0 ? "asc" : "desc");
      rows.sort(function(a, b){
        var va = a.getAttribute("data-sort-"+col) || "";
        var vb = b.getAttribute("data-sort-"+col) || "";
        if (numericCols[col]) {
          var na = parseFloat(va) || 0;
          var nb = parseFloat(vb) || 0;
          return dir * (na - nb);
        }
        return dir * String(va).localeCompare(String(vb), "de");
      });
      rows.forEach(function(r){ tbody.appendChild(r); });
    });
  });
})();
  </script>
</body>
</html>
`)
	return sb.String()
}

func processPrefix(ctx context.Context, cfg *config, mc *minio.Client, uploadMc *minio.Client, uploadBucket string, prefix string, cache *metadataCache, etagMap map[string][]string) error {
	folders, files, err := listPrefix(ctx, mc, cfg.Input.S3.Bucket, prefix)
	if err != nil {
		return err
	}

	for i := range files {
		if files[i].ETag != "" {
			etagMap[files[i].ETag] = append(etagMap[files[i].ETag], files[i].Key)
		}
		ext := strings.ToLower(path.Ext(files[i].Key))
		var metaLine string
		if ext == ".pdf" {
			var title, author, year string
			if ent, ok := cache.Items[files[i].Key]; ok && ent.ETag == files[i].ETag {
				title, author, year = ent.Title, ent.Author, ent.Year
			} else {
				var fetchErr error
				title, author, year, fetchErr = extractPDFMetadata(ctx, mc, cfg.Input.S3.Bucket, files[i].Key)
				if fetchErr != nil {
					fmt.Printf("  %s\n", files[i].Key)
					continue
				}
				cache.Items[files[i].Key] = cacheEntry{ETag: files[i].ETag, Title: title, Author: author, Year: year}
			}
			files[i].Title, files[i].Author, files[i].Year = title, author, year
			{
				meta := []string{}
				if title != "" {
					meta = append(meta, "Title="+title)
				}
				if author != "" {
					meta = append(meta, "Author="+author)
				}
				if year != "" {
					meta = append(meta, "Year="+year)
				}
				if len(meta) == 0 {
					metaLine = "keine Metadaten"
				} else {
					metaLine = strings.Join(meta, ", ")
				}
			}
		}
		if code, err := checkPublicURL(cfg.PublicBaseURL, files[i].Key); err != nil {
			if metaLine != "" {
				fmt.Printf("  %s: %s | URL: Fehler %v\n", files[i].Key, metaLine, err)
			} else {
				fmt.Printf("  %s: URL Fehler %v\n", files[i].Key, err)
			}
		} else if code >= 200 && code < 300 {
			if metaLine != "" {
				fmt.Printf("  %s: %s | URL: %d\n", files[i].Key, metaLine, code)
			} else {
				fmt.Printf("  %s: URL: %d\n", files[i].Key, code)
			}
		} else {
			if metaLine != "" {
				fmt.Printf("  %s: %s | URL: %d\n", files[i].Key, metaLine, code)
			} else {
				fmt.Printf("  %s: URL: %d\n", files[i].Key, code)
			}
		}
	}

	html := generateIndexHTML(cfg, prefix, folders, files)
	indexKey := path.Join(prefix, "index.html")

	if cfg.Output.Local != "" && prefix == "" {
		localPath := cfg.Output.Local
		if err := os.MkdirAll(filepath.Dir(localPath), 0755); err != nil {
			return fmt.Errorf("verzeichnis %s: %w", filepath.Dir(localPath), err)
		}
		if err := os.WriteFile(localPath, []byte(html), 0644); err != nil {
			return fmt.Errorf("lokal schreiben %s: %w", localPath, err)
		}
		fmt.Printf("  %s (lokal)\n", localPath)
	}

	if cfg.Output.S3 != nil {
		putMc, putBucket := uploadMc, uploadBucket
		if putMc == nil {
			putMc, putBucket = mc, cfg.Input.S3.Bucket
		}
		_, err = putMc.PutObject(ctx, putBucket, indexKey, strings.NewReader(html), int64(len(html)), minio.PutObjectOptions{
			ContentType: "text/html; charset=utf-8",
		})
		if err != nil {
			return fmt.Errorf("index upload %s: %w", indexKey, err)
		}
		fmt.Printf("  %s (s3)\n", indexKey)
	}

	for _, folder := range folders {
		subPrefix := path.Join(prefix, folder) + "/"
		if err := processPrefix(ctx, cfg, mc, uploadMc, uploadBucket, subPrefix, cache, etagMap); err != nil {
			return err
		}
	}
	return nil
}

func run(cfgPath string) error {
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		return err
	}
	mc, err := newMinioClient(cfg)
	if err != nil {
		return fmt.Errorf("s3 client: %w", err)
	}
	var uploadMc *minio.Client
	var uploadBucket string
	if cfg.Output.S3 != nil {
		uploadMc, err = newMinioClientFromEnv(cfg.Output.S3.Endpoint, cfg.Output.S3.Region)
		if err != nil {
			return fmt.Errorf("upload client: %w", err)
		}
		uploadBucket = cfg.Output.S3.Bucket
	}
	ctx := context.Background()
	cachePath := cfg.Output.Cache
	if cachePath == "" && cfg.Output.Local != "" {
		cachePath = filepath.Join(filepath.Dir(cfg.Output.Local), "bucket-index-cache.yaml")
	}
	cache, err := loadCache(cachePath)
	if err != nil {
		return fmt.Errorf("cache laden: %w", err)
	}
	fmt.Printf("Bucket: %s\n", cfg.Input.S3.Bucket)
	fmt.Println("Generiere Index-Dateien...")
	etagMap := make(map[string][]string)
	err = processPrefix(ctx, cfg, mc, uploadMc, uploadBucket, "", cache, etagMap)
	if err != nil {
		return err
	}
	if saveErr := saveCache(cachePath, cache); saveErr != nil {
		return fmt.Errorf("cache speichern: %w", saveErr)
	}
	fmt.Println("\nVermutete Dubletten (gleicher ETag):")
	anyDup := false
	for etag, keys := range etagMap {
		if len(keys) > 1 {
			anyDup = true
			fmt.Printf("  ETag %s (%d Dateien):\n", etag, len(keys))
			for _, k := range keys {
				fmt.Printf("    - %s\n", k)
			}
		}
	}
	if !anyDup {
		fmt.Println("  keine gefunden")
	}
	return nil
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintf(os.Stderr, "Verwendung: %s <config.yaml>\n", os.Args[0])
		os.Exit(1)
	}
	if err := run(os.Args[1]); err != nil {
		fmt.Fprintf(os.Stderr, "Fehler: %v\n", err)
		os.Exit(1)
	}
}

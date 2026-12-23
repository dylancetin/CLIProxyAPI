package managementasset

import (
	"bytes"
	_ "embed"
)

// Keep the appearance separate from the downloaded release so its digest stays
// verifiable and automatic panel updates cannot replace the local styling.
//
//go:embed appearance.js
var appearanceScript []byte

//go:embed appearance.css
var appearanceStyle []byte

//go:embed usage.js
var usageScript []byte

//go:embed usage.css
var usageStyle []byte

//go:embed limits.js
var limitsScript []byte

//go:embed limits.css
var limitsStyle []byte

//go:embed api-key-names.js
var apiKeyNamesScript []byte

// WithAppearance injects the local appearance, the Usage and Limits pages and
// server-side API key names into compatible CPAMC releases and returns unknown
// or custom panels untouched.
func WithAppearance(page []byte) []byte {
	if !bytes.Contains(page, []byte("cli-proxy-theme")) || bytes.Contains(page, []byte(`id="cpa-appearance"`)) {
		return page
	}
	page = withServerNameHints(page)
	lower := asciiLower(page)
	headStart := bytes.Index(lower, []byte("<head>"))
	headEnd := bytes.Index(lower, []byte("</head>"))
	if headStart < 0 || headEnd < headStart {
		return page
	}
	headStart += len("<head>")
	// Leave charset metadata at the beginning of the document. The scripts still
	// run before any application script, so they initialize the theme store and
	// see the panel's own management requests from the start.
	if script := bytes.Index(lower[headStart:headEnd], []byte("<script")); script >= 0 {
		headStart += script
	} else {
		headStart = headEnd
	}
	var result bytes.Buffer
	result.Grow(len(page) + len(appearanceScript) + len(appearanceStyle) + len(usageScript) + len(usageStyle) +
		len(limitsScript) + len(limitsStyle) + len(apiKeyNamesScript) + 350)
	result.Write(page[:headStart])
	result.WriteString(`<script id="cpa-appearance">`)
	result.Write(appearanceScript)
	result.WriteString(`</script><script id="cpa-usage">`)
	result.Write(usageScript)
	// The Limits page takes its helpers from the usage script right before it.
	result.WriteString(`</script><script id="cpa-limits">`)
	result.Write(limitsScript)
	result.WriteString(`</script><script id="cpa-api-key-names">`)
	result.Write(apiKeyNamesScript)
	result.WriteString("</script>")
	result.Write(page[headStart:headEnd])
	// The stylesheets go last in <head> so they override release styles.
	result.WriteString(`<style id="cpa-appearance-style">`)
	result.Write(appearanceStyle)
	result.WriteString(`</style><style id="cpa-usage-style">`)
	result.Write(usageStyle)
	result.WriteString(`</style><style id="cpa-limits-style">`)
	result.Write(limitsStyle)
	result.WriteString("</style>")
	result.Write(page[headEnd:])
	return result.Bytes()
}

// asciiLower folds only ASCII letters so every offset found in the result is
// also valid in page; Unicode case mapping can change UTF-8 byte lengths.
func asciiLower(page []byte) []byte {
	lower := make([]byte, len(page))
	for i, c := range page {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		lower[i] = c
	}
	return lower
}

// apiKeyNameHints replaces the release's Edit-dialog hint, which says names
// stay in the browser, now that api-key-names.js stores them on the server.
// Unknown releases simply keep their own wording.
var apiKeyNameHints = [][2]string{
	{"Saved immediately in this browser only, separately for each server. Not included in server configuration. Clear this field to remove the name.",
		"Saved in the server configuration (access.api-key-names) and shared by every browser. Clear this field to remove the name."},
	{"名称立即保存在当前浏览器中，按服务器隔离，不写入服务器配置。清空此字段可移除名称。",
		"名称保存在服务器配置（access.api-key-names）中，所有浏览器共享。清空此字段可移除名称。"},
	{"名稱立即儲存在目前瀏覽器中，依伺服器隔離，不寫入伺服器設定。清空此欄位可移除名稱。",
		"名稱儲存在伺服器設定（access.api-key-names）中，所有瀏覽器共用。清空此欄位可移除名稱。"},
	{"Имя сразу сохраняется только в этом браузере, отдельно для каждого сервера, и не включается в конфигурацию сервера. Очистите поле, чтобы удалить имя.",
		"Имя сохраняется в конфигурации сервера (access.api-key-names) и доступно во всех браузерах. Очистите поле, чтобы удалить имя."},
	{"Được lưu ngay trong trình duyệt này, riêng cho từng máy chủ. Không bao gồm trong cấu hình máy chủ. Xóa trường này để xóa tên.",
		"Được lưu trong cấu hình máy chủ (access.api-key-names) và dùng chung cho mọi trình duyệt. Xóa trường này để xóa tên."},
	{"이 브라우저에만 즉시 저장되며 서버별로 구분됩니다. 서버 설정에는 포함되지 않습니다. 이름을 제거하려면 이 필드를 비우세요.",
		"서버 설정(access.api-key-names)에 저장되며 모든 브라우저에서 공유됩니다. 이름을 제거하려면 이 필드를 비우세요."},
	{"Yalnızca Bu Tarayıcıda, Her Sunucu için Ayrı Olarak Hemen Kaydedilir. Sunucu Yapılandırmasına Dahil Değildir. Adı Kaldırmak için Bu Alanı Temizle.",
		"Sunucu Yapılandırmasına (access.api-key-names) Kaydedilir ve Tüm Tarayıcılarda Paylaşılır. Adı Kaldırmak için Bu Alanı Temizle."},
}

func withServerNameHints(page []byte) []byte {
	for _, hint := range apiKeyNameHints {
		page = bytes.ReplaceAll(page, []byte(`"name_hint":"`+hint[0]+`"`), []byte(`"name_hint":"`+hint[1]+`"`))
	}
	return page
}

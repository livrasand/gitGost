package http

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

var gosterAvatarColors = []string{"#92A1C6", "#146A7C", "#F0AB3D", "#C271B4", "#C20D90"}

func gosterAvatarURL(hash string) string {
	if hash == "" {
		// Hex-encoded "gitgost": the handler only accepts hash-like characters.
		hash = "676974676f7374"
	}
	// Served by this instance so avatars render reliably (no third-party dependency).
	return "https://gitgost.livrasand.com/v1/avatar/beam/" + hash + ".svg"
}

func codebergAvatarURL(hash string) string {
	sum := md5.Sum([]byte(hash))
	return "https://www.gravatar.com/avatar/" + hex.EncodeToString(sum[:]) + "?d=identicon&s=40"
}

func GosterAvatarHandler(c *gin.Context) {
	hash := c.Param("hash")
	hash = strings.TrimSuffix(hash, ".svg")
	if hash == "" || len(hash) > 64 {
		c.String(http.StatusBadRequest, "invalid avatar hash")
		return
	}
	// Only allow safe chars (hex/hash-like).
	for _, r := range hash {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') || r == '-') {
			c.String(http.StatusBadRequest, "invalid avatar hash")
			return
		}
	}

	title := c.DefaultQuery("title", "")
	square := c.Query("square") != "0"
	size := 40
	if s := c.Query("size"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 16 && n <= 256 {
			size = n
		}
	}

	svg := renderBeamAvatar(hash, gosterAvatarColors, size, square, title)
	c.Header("Content-Type", "image/svg+xml; charset=utf-8")
	c.Header("Cache-Control", "public, max-age=31536000, immutable")
	c.String(http.StatusOK, svg)
}

// --- boring-avatars "beam" variant (deterministic), ported to match boring-avatars@1.10.1 defaults. ---

func avatarHashCode(name string) int32 {
	var h int32
	for _, r := range name {
		h = (h<<5 - h) + int32(r)
	}
	return h
}

func avatarGetDigit(num int, nt int) int {
	p := int(math.Pow10(nt))
	if p == 0 {
		p = 1
	}
	v := (num / p) % 10
	if v < 0 {
		v = -v
	}
	return v
}

func avatarGetBoolean(num int, nt int) bool {
	return !(avatarGetDigit(num, nt)%2 != 0)
}

func avatarGetUnit(num int, rng int, idx *int) int {
	val := num % rng
	if idx != nil && (avatarGetDigit(num, *idx)%2) == 0 {
		return -val
	}
	return val
}

func avatarGetRandomColor(num int, colors []string, rng int) string {
	idx := num % rng
	if idx < 0 {
		idx = -idx
	}
	return colors[idx%len(colors)]
}

func avatarContrast(hex string) string {
	hex = strings.TrimPrefix(hex, "#")
	if len(hex) != 6 {
		return "#000000"
	}
	r, err1 := strconv.ParseInt(hex[0:2], 16, 64)
	g, err2 := strconv.ParseInt(hex[2:4], 16, 64)
	b, err3 := strconv.ParseInt(hex[4:6], 16, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return "#000000"
	}
	yiq := (float64(r)*299 + float64(g)*587 + float64(b)*114) / 1000
	if yiq >= 128 {
		return "#000000"
	}
	return "#FFFFFF"
}

type beamData struct {
	wrapperColor      string
	faceColor         string
	backgroundColor   string
	wrapperTranslateX int
	wrapperTranslateY int
	wrapperRotate     int
	wrapperScale      float64
	isMouthOpen       bool
	isCircle          bool
	eyeSpread         int
	mouthSpread       int
	faceRotate        int
	faceTranslateX    float64
	faceTranslateY    float64
}

func generateBeamData(name string, colors []string) beamData {
	num := int(avatarHashCode(name))
	if num < 0 {
		num = -num
	}
	rng := len(colors)
	wrapperColor := avatarGetRandomColor(num, colors, rng)

	preTranslateX := avatarGetUnit(num, 10, intPtr(1))
	wrapperTranslateX := preTranslateX
	if preTranslateX < 5 {
		wrapperTranslateX = preTranslateX + 4
	}
	preTranslateY := avatarGetUnit(num, 10, intPtr(2))
	wrapperTranslateY := preTranslateY
	if preTranslateY < 5 {
		wrapperTranslateY = preTranslateY + 4
	}

	faceTranslateX := float64(wrapperTranslateX)
	if wrapperTranslateX > 6 {
		faceTranslateX = float64(wrapperTranslateX) / 2
	} else {
		faceTranslateX = float64(avatarGetUnit(num, 8, intPtr(1)))
	}
	faceTranslateY := float64(wrapperTranslateY)
	if wrapperTranslateY > 6 {
		faceTranslateY = float64(wrapperTranslateY) / 2
	} else {
		faceTranslateY = float64(avatarGetUnit(num, 7, intPtr(2)))
	}

	return beamData{
		wrapperColor:      wrapperColor,
		faceColor:         avatarContrast(wrapperColor),
		backgroundColor:   avatarGetRandomColor(num+13, colors, rng),
		wrapperTranslateX: wrapperTranslateX,
		wrapperTranslateY: wrapperTranslateY,
		wrapperRotate:     avatarGetUnit(num, 360, nil),
		wrapperScale:      1 + float64(avatarGetUnit(num, 3, nil))/10.0,
		isMouthOpen:       avatarGetBoolean(num, 2),
		isCircle:          avatarGetBoolean(num, 1),
		eyeSpread:         avatarGetUnit(num, 5, nil),
		mouthSpread:       avatarGetUnit(num, 3, nil),
		faceRotate:        avatarGetUnit(num, 10, intPtr(3)),
		faceTranslateX:    faceTranslateX,
		faceTranslateY:    faceTranslateY,
	}
}

func intPtr(v int) *int { return &v }

func renderBeamAvatar(name string, colors []string, size int, square bool, title string) string {
	data := generateBeamData(name, colors)
	maskID := fmt.Sprintf("ggm-%x", sha256.Sum256([]byte("beam:"+name)))[:14]

	rx := "72"
	if square {
		rx = "0" // In react version: r.square?undefined:72 for mask rect rx? actually mask rect uses rx={props.square ? undefined : 72}
	}

	mouth := ""
	if data.isMouthOpen {
		mouth = fmt.Sprintf(`<path d="M15 %d c2 1 4 1 6 0" stroke="%s" fill="none" stroke-linecap="round"/>`, 19+data.mouthSpread, data.faceColor)
	} else {
		mouth = fmt.Sprintf(`<path d="M13,%d a1,0.75 0 0,0 10,0" fill="%s"/>`, 19+data.mouthSpread, data.faceColor)
	}

	rxAttr := ""
	if !square {
		rxAttr = fmt.Sprintf(` rx="%s"`, rx)
	}
	wrapperRx := "6"
	if data.isCircle {
		wrapperRx = "36"
	}

	titleEl := ""
	if title != "" {
		titleEl = fmt.Sprintf("<title>%s</title>", xmlEscape(title))
	} else {
		titleEl = fmt.Sprintf("<title>%s</title>", xmlEscape(name))
	}

	scale := fmt.Sprintf("%.1f", data.wrapperScale)
	// trim trailing .0 for cleanliness
	if strings.HasSuffix(scale, ".0") {
		scale = strings.TrimSuffix(scale, ".0")
	}

	return fmt.Sprintf(`<svg viewBox="0 0 36 36" fill="none" role="img" xmlns="http://www.w3.org/2000/svg" width="%d" height="%d">%s`+
		`<mask id="%s" maskUnits="userSpaceOnUse" x="0" y="0" width="36" height="36"><rect width="36" height="36"%s fill="#FFFFFF"/></mask>`+
		`<g mask="url(#%s)">`+
		`<rect width="36" height="36" fill="%s"/>`+
		`<rect x="0" y="0" width="36" height="36" transform="translate(%d %d) rotate(%d 18 18) scale(%s)" fill="%s" rx="%s"/>`+
		`<g transform="translate(%s %s) rotate(%d 18 18)">`+
		`%s`+
		`<rect x="%g" y="14" width="1.5" height="2" rx="1" stroke="none" fill="%s"/>`+
		`<rect x="%g" y="14" width="1.5" height="2" rx="1" stroke="none" fill="%s"/>`+
		`</g></g></svg>`,
		size, size, titleEl,
		maskID, rxAttr,
		maskID,
		data.backgroundColor,
		data.wrapperTranslateX, data.wrapperTranslateY, data.wrapperRotate, scale, data.wrapperColor, wrapperRx,
		formatFloat(data.faceTranslateX), formatFloat(data.faceTranslateY), data.faceRotate,
		mouth,
		14-float64(data.eyeSpread), data.faceColor,
		20+float64(data.eyeSpread), data.faceColor,
	)
}

func formatFloat(v float64) string {
	s := strconv.FormatFloat(v, 'f', 2, 64)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	if s == "-0" {
		s = "0"
	}
	return s
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;", "'", "&apos;")
	return r.Replace(s)
}

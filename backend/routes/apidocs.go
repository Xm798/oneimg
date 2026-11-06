package routes

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"

	"github.com/gin-gonic/gin"
)

// Bumping the version requires recomputing both hashes:
// curl -fsSL <url> | openssl dgst -sha384 -binary | openssl base64 -A
const (
	swaggerBase         = "https://cdn.jsdelivr.net/npm/swagger-ui-dist@5.34.0/"
	swaggerJS           = swaggerBase + "swagger-ui-bundle.js"
	swaggerCSS          = swaggerBase + "swagger-ui.css"
	swaggerJSIntegrity  = "sha384-9Td7MKiIr2S83E1kZyyVi8KdJw/S8CpAvu0llLyMeg0xq/hDGiZJfVn0fV4llCmK"
	swaggerCSSIntegrity = "sha384-4c3vsE5f+trhFyHrFrLM1fFGUn531NIaC7dcqEWIJdoRQJ5CkJbSuSCwXLpaS1KF"

	// Tokens entered in "Authorize" stay in page memory only (no persistAuthorization).
	swaggerInit = "SwaggerUIBundle({url:'/api/openapi.yaml',dom_id:'#swagger-ui',deepLinking:true,validatorUrl:null})"
)

var (
	apiDocsPage = []byte(`<!doctype html><html><head><meta charset="utf-8"><title>OneImg API</title>` +
		`<link rel="stylesheet" href="` + swaggerCSS + `" integrity="` + swaggerCSSIntegrity + `" crossorigin="anonymous">` +
		`</head><body><div id="swagger-ui"></div>` +
		`<script src="` + swaggerJS + `" integrity="` + swaggerJSIntegrity + `" crossorigin="anonymous"></script>` +
		`<script>` + swaggerInit + `</script></body></html>`)

	// A hash rather than 'self': 'self' would let any same-origin response with a
	// script MIME type, such as stored media, run on this page.
	apiDocsCSP = "default-src 'none'; script-src " + swaggerJS + " " + scriptHash(swaggerInit) +
		"; style-src " + swaggerCSS + "; img-src 'self' data:; connect-src 'self'" +
		"; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; object-src 'none'"
)

func scriptHash(script string) string {
	sum := sha256.Sum256([]byte(script))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

func serveAPIDocs(c *gin.Context) {
	h := c.Writer.Header()
	h.Set("Content-Security-Policy", apiDocsCSP)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	c.Data(http.StatusOK, "text/html; charset=utf-8", apiDocsPage)
}

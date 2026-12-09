package registrytest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// checkRecipe takes what the registry's checkRecipe (src/recipe.ts) takes
// and refuses what it refuses, so a push that passes here passes there.
func TestCheckRecipeIsTheRegistrys(t *testing.T) {
	a, b := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	valid := `{"schemaVersion":1,"mediaType":"application/vnd.jerboa.image.recipe.v1+json","platform":"linux/amd64",` +
		`"architecture":"amd64","config":{},"toolset":{"version":"jerboa-disk/1","boot":"` + a + `","kernel":"` + a + `"},` +
		`"manifest":"{}","blobs":[{"digest":"` + a + `","size":4},{"digest":"` + b + `","size":0}],"diskDigest":"` + b + `","diskSize":4}`
	require.NoError(t, checkRecipe([]byte(valid)))
	refused := map[string]string{
		"not JSON":              `{`,
		"not an object":         `[]`,
		"schema 2":              strings.Replace(valid, `"schemaVersion":1`, `"schemaVersion":2`, 1),
		"another media type":    strings.Replace(valid, "recipe.v1", "recipe.v2", 1),
		"unknown field":         strings.Replace(valid, `"platform"`, `"kernel":"jerboa","platform"`, 1),
		"manifest not a string": strings.Replace(valid, `"manifest":"{}"`, `"manifest":{}`, 1),
		"disk not a digest":     strings.Replace(valid, `"diskDigest":"`+b, `"diskDigest":"`+b[:20], 1),
		"no toolset version":    strings.Replace(valid, `"version":"jerboa-disk/1",`, ``, 1),
		"boot not a digest":     strings.Replace(valid, `"boot":"`+a+`"`, `"boot":""`, 1),
		"no blobs":              strings.Replace(valid, `{"digest":"`+a+`","size":4},{"digest":"`+b+`","size":0}`, ``, 1),
		"unsorted blobs":        strings.Replace(valid, `{"digest":"`+a+`","size":4},{"digest":"`+b+`","size":0}`, `{"digest":"`+b+`","size":0},{"digest":"`+a+`","size":4}`, 1),
		"duplicate blobs":       strings.Replace(valid, `"digest":"`+b+`"`, `"digest":"`+a+`"`, 1),
		"negative size":         strings.Replace(valid, `"size":4`, `"size":-4`, 1),
		"fractional size":       strings.Replace(valid, `"size":4`, `"size":4.5`, 1),
		"uppercase digest":      strings.Replace(valid, `"digest":"`+b+`"`, `"digest":"`+strings.ToUpper(b)+`"`, 1),
	}
	for name, recipe := range refused {
		t.Run(name, func(t *testing.T) {
			require.Error(t, checkRecipe([]byte(recipe)))
		})
	}
}

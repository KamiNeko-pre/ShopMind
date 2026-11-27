package rag

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var validTokenRe = regexp.MustCompile(`^[a-z0-9\p{Han}]+$`)

func TestTokenizeQuery_HyphenatedSKU(t *testing.T) {
	tokens := TokenizeQuery("WH-1000XM5")
	assert.Equal(t, []string{"wh1000xm5", "wh", "1000xm5"}, tokens)

	tokens2 := TokenizeQuery("P2024-001")
	assert.Equal(t, []string{"p2024001", "p2024", "001"}, tokens2)

	assert.Equal(t, "wh1000xm5 wh 1000xm5", NormalizeSKUCode("WH-1000XM5"))
}

func TestTokenizeQuery_ChineseAdjacentHyphenatedSKU(t *testing.T) {
	tokens1 := TokenizeQuery("索尼WH-1000XM5降噪")
	assert.Equal(t, []string{"索尼", "wh1000xm5", "wh", "1000xm5", "降噪"}, tokens1)

	tokens2 := TokenizeQuery("对比WH-1000XM5和WF-1000XM5")
	assert.Equal(t, []string{
		"对比",
		"wh1000xm5", "wh", "1000xm5",
		"和",
		"wf1000xm5", "wf",
	}, tokens2)

	for _, tok := range append(tokens1, tokens2...) {
		assert.Regexp(t, validTokenRe, tok)
	}
}

func TestTokenizeQuery_PunctuationAndQuotes(t *testing.T) {
	tokens := TokenizeQuery(`iPad Pro 12.9" (2024)!`)
	assert.Equal(t, []string{"ipad", "pro", "12", "9", "2024"}, tokens)
	for _, tok := range tokens {
		assert.Regexp(t, validTokenRe, tok)
	}
}

func TestTokenizeQuery_FullWidthPunctuation(t *testing.T) {
	tokens := TokenizeQuery("【旗舰款】索尼（Sony）WH-1000XM5：降噪、音质？！")
	assert.Equal(t, []string{
		"旗舰", "舰款", "索尼", "sony",
		"wh1000xm5", "wh", "1000xm5",
		"降噪", "音质",
	}, tokens)
	for _, tok := range tokens {
		assert.Regexp(t, validTokenRe, tok)
	}
}

func TestTokenizeQuery_MixedChineseAndEnglish(t *testing.T) {
	tokens := TokenizeQuery("Sony WH-1000XM5 主动降噪耳机，夏季闷耳")
	assert.Equal(t, []string{
		"sony",
		"wh1000xm5", "wh", "1000xm5",
		"主动", "动降", "降噪", "噪耳", "耳机",
		"夏季", "季闷", "闷耳",
	}, tokens)
	for _, tok := range tokens {
		assert.Regexp(t, validTokenRe, tok)
	}
}

func TestTokenizeQuery_SingleHanAndMixedRun(t *testing.T) {
	assert.Equal(t, []string{"车"}, TokenizeQuery("车"))
	assert.Equal(t, []string{"1000", "元"}, TokenizeQuery("1000元"))
	assert.Equal(t, []string{"1000", "元降", "降噪"}, TokenizeQuery("1000元降噪"))
}

func TestTokenizeQuery_DeduplicationAndOrder(t *testing.T) {
	tokens := TokenizeQuery("降噪 降噪 WH-1000XM5 wh1000xm5")
	assert.Equal(t, []string{"降噪", "wh1000xm5", "wh", "1000xm5"}, tokens)
}

func TestTokenizeQuery_VeryLongQuery(t *testing.T) {
	longQuery := strings.Repeat("索尼WH-1000XM5降噪耳机 ", 500) + "WF-1000XM5"
	tokens := TokenizeQuery(longQuery)
	assert.Equal(t, []string{
		"索尼", "wh1000xm5", "wh", "1000xm5", "降噪", "噪耳", "耳机",
		"wf1000xm5", "wf",
	}, tokens)
	for _, tok := range tokens {
		assert.Regexp(t, validTokenRe, tok)
	}
}

func TestTokenizeQuery_EmptyAndPunctuationOnly(t *testing.T) {
	cases := []string{
		"",
		"   \t\n ",
		`!"#$%&'()*+,-./:;<=>?@[\]^_` + "`" + `{|}~`,
		"---",
		"？！。，、；：",
	}
	for _, tc := range cases {
		tokens := TokenizeQuery(tc)
		assert.Empty(t, tokens, "expected empty tokens for %q", tc)
	}
}

func TestBuildSearchText(t *testing.T) {
	got := BuildSearchText("Sony WH-1000XM5", "主动降噪耳机", `iPad Pro 12.9"`)
	require.NotEmpty(t, got)
	assert.Equal(t, "sony wh1000xm5 wh 1000xm5 主动 动降 降噪 噪耳 耳机 ipad pro 12 9", got)
}

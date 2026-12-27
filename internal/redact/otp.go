package redact

import (
	"regexp"
	"strings"
)

// oneTimeCode is a one-time code after its label (FT104-01): GitHub's
// "one-time code: WDJB-MJHT", OAuth device/user codes, SMS 验证码. The label
// may be followed by up to three joiners (colon, equals, "is", 是/为; so
// "验证码是：" and "code is:", BG216-01), an opening quote or nothing; the
// value is 4–12 letters or digits in up to three groups joined by "-" ("_"
// counts as part of a group, never as a character of the code).
// Group 4 is a "-" right after the third group: a longer chain is not a
// code.
var oneTimeCode = regexp.MustCompile(`(?i)(验证码|\b(?:verification|one-time|device|user)[ \t]+code\b)` +
	`((?:[ \t]*(?:[:=：＝]|\bis\b|[是为])){0,3}[ \t]*[「“"']?)` +
	`([A-Za-z0-9_]+(?:-[A-Za-z0-9_]+){0,2})(-?)`)

func containsASCIIFoldCode(s string) bool {
	for i := 0; i+4 <= len(s); i++ {
		if (s[i]|0x20) == 'c' && (s[i+1]|0x20) == 'o' && (s[i+2]|0x20) == 'd' && (s[i+3]|0x20) == 'e' {
			return true
		}
	}
	return false
}

// otpEdits mask the value of every labelled one-time code. A value counts
// only if it has a digit or no lower-case letter, so the words in "the
// verification code expired" stay.
func otpEdits(s string) []edit {
	if !strings.Contains(s, "验证码") && !containsASCIIFoldCode(s) {
		return nil
	}
	return otpEditsCore(s)
}

func otpEditsWith(s string, f redactFeatures) []edit {
	if !f.otp {
		return nil
	}
	return otpEditsCore(s)
}

func otpEditsCore(s string) []edit {
	var out []edit
	for _, m := range oneTimeCode.FindAllStringIndex(s, -1) {
		sub := oneTimeCode.FindStringSubmatch(s[m[0]:m[1]])
		v := sub[3]
		n := len(v) - strings.Count(v, "-") - strings.Count(v, "_")
		if sub[4] != "" || n < 4 || n > 12 || !strings.ContainsAny(v, "0123456789") && strings.ToUpper(v) != v {
			continue
		}
		if e, ok := replaced(s, m[0], m[1], sub[1]+sub[2]+Mask+sub[4]); ok {
			out = append(out, e)
		}
	}
	return out
}

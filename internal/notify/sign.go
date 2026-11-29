package notify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
)

// larkSign implements the Feishu/Lark custom-bot signature:
//
//	stringToSign = timestamp + "\n" + secret
//	sign         = base64(HMAC-SHA256(key=stringToSign, data=""))
//
// timestamp is the seconds string exactly as sent in the payload.
func larkSign(timestamp, secret string) string {
	mac := hmac.New(sha256.New, []byte(timestamp+"\n"+secret))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func larkTimestamp(unix int64) string { return strconv.FormatInt(unix, 10) }

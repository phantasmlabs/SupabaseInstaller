package contracts

func SocialProviderName(id string) string {
	switch id {
	case "wechat":
		return "WeChat"
	case "weibo":
		return "Weibo"
	case "alipay":
		return "Alipay"
	case "douyin":
		return "Douyin"
	case "tiktok":
		return "TikTok"
	case "taobao":
		return "Taobao"
	}
	return ""
}

// SocialCredentials is write-only. It never belongs in a runtime snapshot.
type SocialCredentials struct {
	AppID        string `json:"appId"`
	AppSecret    string `json:"appSecret"`
	PublicKey    string `json:"publicKey,omitempty"`
	Mode         string `json:"mode,omitempty"`
	AppCert      string `json:"appCert,omitempty"`
	PlatformCert string `json:"platformCert,omitempty"`
	RootCert     string `json:"rootCert,omitempty"`
}

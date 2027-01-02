package contracts

type SetupStatusResponse struct {
	LoginRequired    bool   `json:"loginRequired,omitempty"`
	TurnstileSiteKey string `json:"turnstileSiteKey,omitempty"`
	Required         bool   `json:"required"`
}

type SetupRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type SetupResponse struct {
	RecoveryCodes []string `json:"recoveryCodes"`
}

type LoginRequest struct {
	TurnstileToken string `json:"turnstileToken,omitempty"`
	Code           string `json:"code,omitempty"`
	Username       string `json:"username"`
	Password       string `json:"password"`
}

type SessionResponse struct {
	ViewID             string `json:"viewId,omitempty"`
	Role               string `json:"role,omitempty"`
	MFA                bool   `json:"mfa,omitempty"`
	Username           string `json:"username"`
	MustChangePassword bool   `json:"mustChangePassword"`
	CSRFToken          string `json:"csrfToken"`
}

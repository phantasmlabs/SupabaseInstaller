package contracts

type SetupStatusResponse struct {
	Required bool `json:"required"`
}

type SetupRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type SetupResponse struct {
	RecoveryCodes []string `json:"recoveryCodes"`
}

type LoginRequest struct {
	Code     string `json:"code,omitempty"`
	Username string `json:"username"`
	Password string `json:"password"`
}

type SessionResponse struct {
	ViewID             string `json:"viewId,omitempty"`
	Role               string `json:"role,omitempty"`
	MFA                bool   `json:"mfa,omitempty"`
	Username           string `json:"username"`
	MustChangePassword bool   `json:"mustChangePassword"`
	CSRFToken          string `json:"csrfToken"`
}

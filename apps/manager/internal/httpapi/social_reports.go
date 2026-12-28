package httpapi

import (
	"net/http"
	"regexp"

	"supabase-manager/apps/manager/internal/hapreflight"
)

func registerSocialReports(public, protected *http.ServeMux, options RouterOptions) {
	if options.HAReservations != nil {
		if options.Projects.AuthAdmin != nil && options.Projects.AuthAdmin.SocialHA != nil {
			handlers := projectHandlers{options.Projects}
			reports := hapreflight.Reservations{Store: options.HAReservations, Agent: options.Nodes}
			protected.HandleFunc("GET /api/ha/servers/{id}/auth/login-report", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Cache-Control", "no-store")
				id := r.PathValue("id")
				admin := options.Projects.AuthAdmin
				if reservationID.MatchString(id) && admin.HAReportReady(r.Context(), id) {
					report, err := reports.LoginReport(r.Context(), id)
					if err == nil && admin.HAReportReady(r.Context(), id) {
						writeJSON(w, 200, report)
						return
					}
				}
				writeError(w, 503, "LOGIN_REPORT_UNAVAILABLE", "HA login report unavailable")
			})
			protected.HandleFunc("GET /api/ha/servers/{id}/auth/social/{provider}", handlers.haSocial)
			protected.HandleFunc("PUT /api/ha/servers/{id}/auth/social/{provider}", handlers.haSocial)
		}
	}
}

var reservationID = regexp.MustCompile("^[a-f0-9]{32}$")

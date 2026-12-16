package httpapi

import (
	"errors"
	"net/http"

	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func registerHAAllocations(public, protected *http.ServeMux, guard http.Handler, s hapreflight.Reservations, empty func(http.ResponseWriter, *http.Request) bool) {
	const path = "/api/ha/allocations"
	registerHACreation(protected, s)
	public.Handle(path, guard)
	public.Handle(path+"/", guard)
	protected.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
		if !empty(w, r) {
			return
		}
		rows, err := s.Store.HAAllocations(r.Context())
		if err != nil {
			writeHAError(w, err)
			return
		}
		if rows == nil {
			rows = []contracts.HAAllocation{}
		}
		writeJSON(w, 200, map[string]any{"allocations": rows})
	})
	action := func(pattern string, fn func(http.ResponseWriter, *http.Request, string) error) {
		protected.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !empty(w, r) {
				return
			}
			id := r.PathValue("id")
			if !reservationID.MatchString(id) {
				writeError(w, 400, "INVALID_HA_REQUEST", "Invalid stage or allocation ID")
				return
			}
			if err := fn(w, r, id); err != nil {
				switch {
				case errors.Is(err, store.ErrNotFound):
					writeError(w, 404, "HA_ALLOCATION_NOT_FOUND", "Stage or active allocation not found. Refresh the list.")
				case errors.Is(err, store.ErrHAConflict):
					writeError(w, 409, "HA_ALLOCATION_CONFLICT", "The allocation or resource claims have changed. Refresh the list and check for pending cleanup.")
				default:
					writeHAError(w, err)
				}
			}
		})
	}
	// The stages subtree is already behind the same authenticated guard.
	action("POST /api/ha/stages/{id}/allocate", func(w http.ResponseWriter, r *http.Request, id string) error {
		result, created, err := s.Allocate(r.Context(), id)
		if err != nil {
			return err
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		writeJSON(w, status, result)
		return nil
	})
	action("POST "+path+"/{id}/verify", func(w http.ResponseWriter, r *http.Request, id string) error {
		result, err := s.VerifyAllocation(r.Context(), id)
		if err != nil {
			return err
		}
		writeJSON(w, 200, result)
		return nil
	})
	action("DELETE "+path+"/{id}", func(w http.ResponseWriter, r *http.Request, id string) error {
		if err := s.Store.ReleaseHAAllocation(r.Context(), id); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

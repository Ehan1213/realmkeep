package web

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Ehan1213/realmkeep/internal/core"
)

type backupRowView struct {
	Backup       core.Backup
	InstanceSlug string
}

type backupsPageData struct {
	basePageData
	Instances []core.Instance
	Backups   []backupRowView
}

func (s *Server) handleBackupsGet(w http.ResponseWriter, r *http.Request) {
	data := s.buildBackupsData(r)
	s.render(w, http.StatusOK, "backups.html", data)
}

func (s *Server) buildBackupsData(r *http.Request) backupsPageData {
	ctx := r.Context()
	data := backupsPageData{
		basePageData: s.baseData(r, "backups", true),
	}

	hostID := ""
	if h, err := s.resolveHost(ctx); err == nil && h != nil {
		hostID = h.ID
	}
	instances, err := s.svc.ListInstances(ctx, hostID)
	if err != nil {
		data.FlashError = err.Error()
		return data
	}
	data.Instances = instances

	for _, inst := range instances {
		list, err := s.svc.ListBackups(ctx, inst.ID)
		if err != nil {
			continue
		}
		for _, b := range list {
			data.Backups = append(data.Backups, backupRowView{
				Backup:       b,
				InstanceSlug: inst.Slug,
			})
		}
	}

	sort.SliceStable(data.Backups, func(i, j int) bool {
		return data.Backups[i].Backup.CreatedAt.After(data.Backups[j].Backup.CreatedAt)
	})
	return data
}

func (s *Server) handleBackupCreatePost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		data := s.buildBackupsData(r)
		data.FlashError = "Invalid form submission"
		s.render(w, http.StatusBadRequest, "backups.html", data)
		return
	}

	instID := strings.TrimSpace(r.FormValue("instance_id"))
	kind := core.BackupKind(strings.TrimSpace(r.FormValue("kind")))
	if kind == "" {
		kind = core.BackupKindManual
	}
	tag := strings.TrimSpace(r.FormValue("tag"))

	b, err := s.svc.BackupInstance(ctx, webActor(), instID, kind, tag)
	if err != nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		data := s.buildBackupsData(r)
		data.FlashError = err.Error()
		s.render(w, http.StatusBadRequest, "backups.html", data)
		return
	}

	if wantsJSON(r) {
		writeJSON(w, http.StatusCreated, b)
		return
	}
	http.Redirect(w, r, "/backups?msg="+url.QueryEscape("Created backup "+b.ID), http.StatusSeeOther)
}

func (s *Server) handleBackupDownloadGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	b, rc, err := s.svc.OpenBackup(r.Context(), id)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer rc.Close()

	filename := filepath.Base(b.ArchivePath)
	if filename == "" || filename == "." || filename == "/" {
		filename = b.ID + ".tar.zst"
	}
	filename = strings.ReplaceAll(filename, `"`, "")

	w.Header().Set("Content-Type", "application/zstd")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	if b.SizeBytes > 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", b.SizeBytes))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func (s *Server) handleBackupRestorePost(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.svc.RestoreBackup(r.Context(), webActor(), id); err != nil {
		if wantsJSON(r) {
			status := http.StatusUnprocessableEntity
			if errors.Is(err, core.ErrNotFound) {
				status = http.StatusNotFound
			}
			writeJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		data := s.buildBackupsData(r)
		data.FlashError = err.Error()
		s.render(w, http.StatusUnprocessableEntity, "backups.html", data)
		return
	}

	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "restored"})
		return
	}
	http.Redirect(w, r, "/backups?msg="+url.QueryEscape("Restored backup "+id), http.StatusSeeOther)
}

func (s *Server) handleBackupDeletePost(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.svc.DeleteBackup(r.Context(), webActor(), id); err != nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		data := s.buildBackupsData(r)
		data.FlashError = err.Error()
		s.render(w, http.StatusBadRequest, "backups.html", data)
		return
	}

	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
		return
	}
	http.Redirect(w, r, "/backups?msg="+url.QueryEscape("Deleted backup "+id), http.StatusSeeOther)
}

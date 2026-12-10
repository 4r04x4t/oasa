package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/observer"
	"onlineaudiostreamarchiver/internal/telegram"
)

// Observed servers in the bot (icecast-observer). Like every command, these
// only read or write the database inside tx; the poller does the network
// work.

func init() {
	helpLines = append(helpLines,
		"/servers - observed Icecast/SHOUTcast servers",
		"/server ID [PAGE] - mounts with title and listeners",
		"/mount ID - one mount's details",
		"/observe URL and /unobserve ID - observe a server or stop (admin)",
	)
}

const observerPageSize = 10

func (h *TelegramCommands) observerCommand(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (string, error) {
	lang := h.Language
	switch update.Command {
	case "servers":
		servers, err := observer.ListServers(ctx, tx)
		if err != nil {
			return "", err
		}
		lines := make([]string, 0, len(servers))
		for _, s := range servers {
			state := i18n.T(lang, "waiting for the first poll")
			switch {
			case !s.Enabled:
				state = i18n.T(lang, "paused")
			case s.LastError != "":
				state = i18n.Tf(lang, "error: %s", i18n.T(lang, s.LastError))
			case s.LastOKAt != "":
				state = i18n.T(lang, "OK")
			}
			lines = append(lines, i18n.Tf(lang, "%d: %s (%s) – %s; %d of %d mounts online, %d listeners",
				s.ID, s.DisplayName(), s.Kind, state, s.Online, s.Mounts, s.Listeners))
		}
		return telegramText(lang, i18n.T(lang, "Observed servers"), lines), nil
	case "server":
		id, page, ok := telegram.ParseStationPage(update.Argument)
		if !ok {
			return i18n.T(lang, "Invalid ID."), nil
		}
		server, err := observer.GetServer(ctx, tx, id)
		if errors.Is(err, observer.ErrNotFound) {
			return i18n.T(lang, "Observed server not found."), nil
		} else if err != nil {
			return "", err
		}
		mounts, err := observer.ListMounts(ctx, tx, id, observerPageSize, (page-1)*observerPageSize)
		if err != nil {
			return "", err
		}
		lines := make([]string, 0, len(mounts))
		for _, m := range mounts {
			name := m.Name
			if name == "" {
				name = m.Mount.Mount
			}
			line := fmt.Sprintf("%d: %s", m.ID, name)
			if !m.Online {
				line += " – " + i18n.T(lang, "offline")
			} else {
				if m.Title != "" {
					line += " – " + m.Title
				}
				line += " " + i18n.Tf(lang, "(%d listeners)", m.Listeners)
			}
			lines = append(lines, line)
		}
		return telegramText(lang, i18n.Tf(lang, "%s - mounts (page %d)", server.DisplayName(), page), lines), nil
	case "mount":
		id, err := strconv.ParseInt(update.Argument, 10, 64)
		if err != nil || id < 1 {
			return i18n.T(lang, "Invalid ID."), nil
		}
		m, err := observer.GetMount(ctx, tx, id)
		if errors.Is(err, observer.ErrNotFound) {
			return i18n.T(lang, "Observed mount not found."), nil
		} else if err != nil {
			return "", err
		}
		heading := m.Name
		if heading == "" {
			heading = m.Mount.Mount
		}
		lines := []string{m.ListenURL}
		if !m.Online {
			lines = append(lines, i18n.Tf(lang, "Offline; last seen %s", m.LastSeen))
		}
		if m.Title != "" {
			lines = append(lines, i18n.Tf(lang, "Now: %s (since %s)", m.Title, m.TitleSince))
		}
		lines = append(lines, i18n.Tf(lang, "Listeners: %d (peak %d)", m.Listeners, m.Peak))
		var format []string
		if m.Codec != "" {
			format = append(format, strings.ToUpper(m.Codec))
		}
		if m.Bitrate > 0 {
			format = append(format, fmt.Sprintf("%d kbit/s", m.Bitrate))
		}
		if m.SampleRate > 0 {
			format = append(format, fmt.Sprintf("%d Hz", m.SampleRate))
		}
		if len(format) > 0 {
			lines = append(lines, strings.Join(format, " · "))
		}
		if m.Genre != "" {
			lines = append(lines, i18n.Tf(lang, "Genre: %s", m.Genre))
		}
		if m.Description != "" {
			lines = append(lines, m.Description)
		}
		if m.ServerURL != "" {
			lines = append(lines, m.ServerURL)
		}
		for _, link := range m.Links {
			lines = append(lines, i18n.Tf(lang, "Linked station: %d: %s", link.StationID, link.StationName))
		}
		return telegramText(lang, heading, lines), nil
	case "observe":
		settings := observer.ServerSettings{BaseURL: update.Argument, Enabled: true}
		if err := settings.Normalize(); err != nil {
			return i18n.T(lang, err.Error()), nil
		}
		id, err := observer.CreateServer(ctx, tx, settings, time.Now())
		if errors.Is(err, observer.ErrDuplicate) {
			return i18n.T(lang, err.Error()), nil
		} else if err != nil {
			return "", err
		}
		return i18n.Tf(lang, "Observing %s as server %d; the first poll follows shortly.", settings.BaseURL, id), nil
	case "unobserve":
		id, err := strconv.ParseInt(update.Argument, 10, 64)
		if err != nil || id < 1 {
			return i18n.T(lang, "Invalid ID."), nil
		}
		switch err := observer.DeleteServer(ctx, tx, id); {
		case errors.Is(err, observer.ErrNotFound):
			return i18n.T(lang, "Observed server not found."), nil
		case errors.Is(err, observer.ErrDeclared):
			return i18n.T(lang, err.Error()), nil
		case err != nil:
			return "", err
		}
		return i18n.Tf(lang, "Server %d is no longer observed.", id), nil
	}
	return i18n.T(lang, "This action is not supported."), nil
}

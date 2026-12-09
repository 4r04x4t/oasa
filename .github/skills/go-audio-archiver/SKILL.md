---
name: go-audio-archiver
description: Develop and validate Go audio archiving, recording, and cross-segment media behavior without touching a live archive.
---

1. Use a temporary storage directory and synthetic local streams for tests.
   Never start an arbitrary public station or operate on a live archive.
2. Keep legacy SQLite data and recordings intact; use read-only inspection or
   an SQLite-aware backup before testing changes against existing data.
3. Execute FFmpeg and ffprobe with argument arrays, never a shell command built
   from user input. Validate paths and probe finalized output, not just exit
   codes. Preserve explicit errors and prevent overwrites.
4. Verify reconnect, clean shutdown, crash recovery, segment boundaries, gaps,
   seeking and exported content with local fixtures. Short tests do not prove
   24/7 reliability or perceptual quality.
5. Test authentication, byte ranges, clip access and publish permissions
   separately. Never send credentials or private audio to an external service
   during validation without explicit authorization.

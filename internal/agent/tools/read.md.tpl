Reads a file from the local filesystem by absolute path, prefixing each line with its number (right-aligned, then `|`).

- The path must be absolute, not relative. It is okay to read a file that does not exist; an error will be returned.
- Reads up to {{ .DefaultReadLimit }} lines from the start by default; use offset and limit to read later sections. At most {{ .MaxReadSizeKB }}KB of file content is returned.
- Renders images (PNG, JPEG, GIF, WebP) visually.
{{ if .SupportsPDF -}}
- Reads whole PDFs up to {{ .MaxPDFSizeMiB }} MiB. Omit offset and limit for PDFs.
{{ end -}}
{{ if .RecordingFormats -}}
- Reads whole recordings ({{ .RecordingFormats }}) up to {{ .MaxRecordingBytes }} bytes per file. Omit offset and limit for recordings.
{{ end -}}
- Reads files only, not directories — use ls for those.
- If you read a file that exists but has empty contents you will receive a warning in place of file contents.

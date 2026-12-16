Fetch a web URL and return content as markdown. Large pages (>50KB) are saved to a temp file for grep/read.
{{- if .DeepSeek }} Public URLs including query parameters are sent to the configured DeepSeek Fetch service. Temporary failures may cause a direct request.{{- end }}
{{- if .GhAvailable }} For GitHub content when an exact repo, issue, or PR link is provided, use `gh` CLI in bash instead.{{- end }}

{{- $indent := index (findRE `[ \t]*$` .Inner) 0 | default "" -}}
{{- $prefix := printf "\n%s> " $indent -}}
> **{{ .Get "type" | default "note" | upper }}{{ with .Get "title" }} · {{ . }}{{ end }}**
{{ $indent }}>
{{ $indent }}> {{ replace (strings.TrimSpace .Inner) "\n" $prefix }}

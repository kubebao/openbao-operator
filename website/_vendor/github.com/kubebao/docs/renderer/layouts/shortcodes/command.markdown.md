{{- $inner := .Inner -}}
{{- $block := partial "command-content.html" $inner -}}
{{- $language := "bash" -}}
{{- if findRE `^([a-zA-Z]+:|- name:)` $block.code -}}
  {{- $language = "yaml" -}}
{{- else if hasPrefix $block.code "path " -}}
  {{- $language = "hcl" -}}
{{- else if hasPrefix $block.code "[" -}}
  {{- $language = "json" -}}
{{- end -}}
{{- $label := .Get "label" | default "terminal" -}}
{{- $title := .Get "title" | default "Run this command" -}}
{{- $fence := printf "%s```" $block.indent -}}
**{{ $label }}** · {{ $title }}

{{ $fence }}{{ $language }}
{{ $block.indent }}{{ replace $block.code "\n" (printf "\n%s" $block.indent) }}
{{ $fence }}

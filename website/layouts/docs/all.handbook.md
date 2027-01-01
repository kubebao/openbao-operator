# {{ .Title }}

{{ partial "manual-line.html" .Site }}
{{- $line := index hugo.Data.version_lines .Site.Version.Name }}
{{- with $line.sourceRef }} · Source {{ . }}{{ else }}{{ with .GitInfo }} · Page revision {{ .Hash }}{{ end }}{{ end }}
{{- if $line.showNotice }}

{{ $line.notice }}
{{- end }}

[Canonical page]({{ (.OutputFormats.Get "html").Permalink }}) · [Manual index]({{ ((.Site.GetPage "/docs").OutputFormats.Get "llms").Permalink }})
{{- with .Description }}

{{ . }}
{{- end }}

{{- /* Older section pages use a small HTML link grid. Keep the labels and destinations in plain Markdown. */ -}}
{{- $body := .RenderShortcodes | strings.TrimSpace -}}
{{- $body = replaceRE `(?m)^ *<a href="([^"]+)"><strong>(.+?)</strong><p>(.+?)</p></a>` "- [$2]($1) · $3" $body -}}
{{- $body = replaceRE `(?m)^<div class="link-grid">\n|^</div>$` "" $body -}}
{{- /* A custom heading ID is a Goldmark attribute, not part of the heading text. */ -}}
{{- $body = replaceRE `(?m)^(#{1,6} .+) \{#[\w-]+\}$` "$1" $body -}}
{{- $base := urls.Parse (.OutputFormats.Get "html").Permalink -}}
{{- range findRESubmatch `\]\(([^)#:\s]+(?:#[^)\s]*)?)\)` $body | uniq -}}
  {{- $url := $base.ResolveReference (urls.Parse (index . 1)) -}}
  {{- $body = replace $body (index . 0) (printf "](%s)" $url.String) -}}
{{- end }}

{{ $body }}
{{- if and .Pages (not .Params.hideChildren) }}

## Pages in this section
{{ range .Pages.ByWeight }}
- [{{ .Title }}]({{ (.OutputFormats.Get "Handbook").Permalink }}) · {{ .Description }}
{{- end }}
{{- end }}

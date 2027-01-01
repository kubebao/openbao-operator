{{ with .Get "title" }}**{{ . }}**

{{ end }}{{ strings.TrimSpace .Inner }}

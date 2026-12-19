---
doc_type: problem
title: {{quote .Title}}
{{- if .Design}}
design_id: [{{join .Design}}]
{{- end}}
{{- if .Devlog}}
devlog: [{{join .Devlog}}]
{{- end}}
---
# {{.Title}}

What goes wrong, where, and since when. The documents of this set: [[root-cause]],
[[fix]], [[verification]].

## Symptoms

## Impact

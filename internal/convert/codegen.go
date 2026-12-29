package convert

import (
	"strings"

	"apistorm/internal/engine"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
)

type Lang struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

var Languages = []Lang{{"curl-bash", "cURL (bash)"}, {"curl-cmd", "cURL (Windows cmd)"}, {"fetch", "JavaScript (fetch)"}, {"python", "Python (requests)"}, {"go", "Go (net/http)"}, {"java", "Java (HttpClient)"},
	{"php", "PHP (cURL)"}, {"powershell", "PowerShell"}, {"httpie", "HTTPie"}}

// Code writes the request in another language.
func Code(lang string, p *engine.Prepared, insecure bool) (string, error) {
	// a multipart Content-Type needs a boundary, which the libraries add themselves
	headers := p.Headers
	if p.HasBasic && (lang == "fetch" || lang == "go" || lang == "java" || lang == "php") {
		headers = append(headers[:len(headers):len(headers)], engine.Header{"Authorization", "Basic <base64 of " + p.BasicUser + ":password>"})
	}
	var b strings.Builder
	line := func(s ...string) { b.WriteString(strings.Join(s, "") + "\n") }
	body := string(p.Body)
	form := p.FormFields
	switch lang {
	case "", "curl-bash", "curl-cmd":
		return ToCurl(p, lang == "curl-cmd", insecure), nil
	case "fetch":
		if form != nil {
			line("const form = new FormData();")
			for _, f := range form {
				if f.Type == "file" {
					line("form.append(", js(f.Key), ", fileInput.files[0]); // ", fileName(f))
				} else {
					line("form.append(", js(f.Key), ", ", js(string(f.Value)), ");")
				}
			}
			line()
		}
		line("const res = await fetch(", js(p.URL), ", {")
		line("  method: ", js(p.Method), ",")
		line("  headers: {")
		for _, h := range headers {
			line("    ", js(h[0]), ": ", js(h[1]), ",")
		}
		line("  },")
		if form != nil {
			line("  body: form,")
		} else if v, err := ojson.Parse(p.Body); err == nil && strings.Contains(p.Header("content-type"), "json") {
			line("  body: JSON.stringify(", strings.ReplaceAll(ojson.Pretty(v), "\n", "\n  "), "),")
		} else if body != "" {
			line("  body: ", js(body), ",")
		}
		line("});")
		b.WriteString("console.log(res.status, await res.text());")
	case "python":
		line("import requests\n\nurl = ", js(p.URL), "\nheaders = {")
		for _, h := range headers {
			line("    ", js(h[0]), ": ", js(h[1]), ",")
		}
		line("}")
		args := "url, headers=headers"
		if p.HasBasic {
			args += ", auth=(" + js(p.BasicUser) + ", " + js(p.BasicPass) + ")"
		}
		if form != nil {
			data, files := "data = {\n", "files = {\n"
			for _, f := range form {
				if f.Type == "file" {
					files += "    " + js(f.Key) + ": open(" + js(fileName(f)) + ", \"rb\"),\n"
				} else {
					data += "    " + js(f.Key) + ": " + js(string(f.Value)) + ",\n"
				}
			}
			line(data, "}\n", files, "}")
			args += ", data=data, files=files"
		} else if body != "" {
			line("payload = ", js(body))
			args += `, data=payload.encode("utf-8")`
		}
		if insecure {
			args += ", verify=False"
		}
		b.WriteString("\nresponse = requests.request(" + js(p.Method) + ", " + args + ", timeout=30)\nprint(response.status_code)\nprint(response.text)")
	case "go":
		if form != nil {
			line("// add the form fields with mime/multipart: ", fieldNames(form))
		}
		arg := "nil"
		if body != "" {
			arg = "strings.NewReader(" + js(body) + ")"
		}
		line("req, err := http.NewRequest(", js(p.Method), ", ", js(p.URL), ", ", arg, ")\nif err != nil {\n\tlog.Fatal(err)\n}")
		for _, h := range headers {
			line("req.Header.Set(", js(h[0]), ", ", js(h[1]), ")")
		}
		b.WriteString("res, err := http.DefaultClient.Do(req)\nif err != nil {\n\tlog.Fatal(err)\n}\ndefer res.Body.Close()\nout, _ := io.ReadAll(res.Body)\nfmt.Println(res.StatusCode, string(out))")
	case "java":
		if form != nil {
			line("// HttpClient has no multipart support; build the body for: ", fieldNames(form))
		}
		line("HttpRequest request = HttpRequest.newBuilder(URI.create(", js(p.URL), "))")
		for _, h := range headers {
			line("    .header(", js(h[0]), ", ", js(h[1]), ")")
		}
		pub := "HttpRequest.BodyPublishers.noBody()"
		if body != "" {
			pub = "HttpRequest.BodyPublishers.ofString(" + js(body) + ")"
		}
		line("    .method(", js(p.Method), ", ", pub, ")\n    .build();")
		b.WriteString("HttpResponse<String> response = HttpClient.newHttpClient().send(request, HttpResponse.BodyHandlers.ofString());\nSystem.out.println(response.statusCode() + \" \" + response.body());")
	case "php":
		q := func(s string) string { return "'" + strings.NewReplacer(`\`, `\\`, "'", `\'`).Replace(s) + "'" }
		line("<?php\n$ch = curl_init(", q(p.URL), ");\ncurl_setopt_array($ch, [\n    CURLOPT_RETURNTRANSFER => true,\n    CURLOPT_CUSTOMREQUEST => ", q(p.Method), ",\n    CURLOPT_HTTPHEADER => [")
		for _, h := range headers {
			line("        ", q(h[0]+": "+h[1]), ",")
		}
		line("    ],")
		if form != nil {
			line("    CURLOPT_POSTFIELDS => [")
			for _, f := range form {
				v := q(string(f.Value))
				if f.Type == "file" {
					v = "new CURLFile(" + q(fileName(f)) + ")"
				}
				line("        ", q(f.Key), " => ", v, ",")
			}
			line("    ],")
		} else if body != "" {
			line("    CURLOPT_POSTFIELDS => ", q(body), ",")
		}
		if insecure {
			line("    CURLOPT_SSL_VERIFYPEER => false,")
		}
		b.WriteString("]);\n$response = curl_exec($ch);\necho curl_getinfo($ch, CURLINFO_HTTP_CODE), ' ', $response;")
	case "powershell":
		q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
		line("$headers = @{")
		for _, h := range headers {
			if !strings.EqualFold(h[0], "content-type") {
				line("  ", q(h[0]), " = ", q(h[1]))
			}
		}
		if p.HasBasic {
			line("  'Authorization' = 'Basic ' + [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes(", q(p.BasicUser+":"+p.BasicPass), "))")
		}
		line("}")
		args := "-Uri " + q(p.URL) + " -Method " + p.Method + " -Headers $headers"
		if form != nil {
			line("$form = @{")
			for _, f := range form {
				v := q(string(f.Value))
				if f.Type == "file" {
					v = "Get-Item " + q(fileName(f))
				}
				line("  ", q(f.Key), " = ", v)
			}
			line("}")
			args += " -Form $form"
		} else if body != "" {
			line("$body = ", q(body))
			args += " -Body $body"
			if ct := p.Header("content-type"); ct != "" {
				args += " -ContentType " + q(ct)
			}
		}
		if insecure {
			args += " -SkipCertificateCheck"
		}
		b.WriteString("$response = Invoke-WebRequest " + args + "\n$response.StatusCode\n$response.Content")
	case "httpie":
		q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
		parts := []string{"http"}
		if p.HasBasic {
			parts = append(parts, "-a "+q(p.BasicUser+":"+p.BasicPass))
		}
		if insecure {
			parts = append(parts, "--verify=no")
		}
		if form != nil {
			parts = append(parts, "--multipart")
		}
		parts = append(parts, p.Method, q(p.URL))
		for _, h := range headers {
			parts = append(parts, q(h[0]+":"+h[1]))
		}
		for _, f := range form {
			if f.Type == "file" {
				parts = append(parts, q(f.Key+"@"+fileName(f)))
			} else {
				parts = append(parts, q(f.Key+"="+string(f.Value)))
			}
		}
		if body != "" && form == nil {
			b.WriteString("printf '%s' " + q(body) + " | ")
		}
		b.WriteString(strings.Join(parts, " \\\n  "))
	default:
		return "", model.Errf(400, "Unknown language %s", lang)
	}
	return b.String(), nil
}

func fieldNames(form []model.KV) string {
	var n []string
	for _, f := range form {
		n = append(n, f.Key)
	}
	return strings.Join(n, ", ")
}

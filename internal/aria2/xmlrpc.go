package aria2

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// aria2 XML-RPC 兼容端点（POST /rpc，Content-Type: text/xml）。
// 解析 <methodCall> 的 methodName 与 params，转成与 JSON-RPC 相同的 dispatch 调用，
// 再把结果/错误编码为 <methodResponse>。与 JSON-RPC 共用 token 鉴权与 Origin/Sec-Fetch-Site/Host 闸门。
//
// 支持的值类型：string / i4 / int / boolean / double / base64 / array / struct；dateTime 按字符串处理。

type xmlRPCValue struct {
	String  *string       `xml:"string"`
	Int     *string       `xml:"i4"`
	Int2    *string       `xml:"int"`
	Boolean *string       `xml:"boolean"`
	Double  *string       `xml:"double"`
	Base64  *string       `xml:"base64"`
	Array   *xmlRPCArray  `xml:"array"`
	Struct  *xmlRPCStruct `xml:"struct"`
}

type xmlRPCArray struct {
	Values []xmlRPCValue `xml:"data>value"`
}

type xmlRPCStruct struct {
	Members []xmlRPCMember `xml:"member"`
}

type xmlRPCMember struct {
	Name  string      `xml:"name"`
	Value xmlRPCValue `xml:"value"`
}

type xmlRPCParam struct {
	Value xmlRPCValue `xml:"value"`
}

type xmlRPCMethodCall struct {
	XMLName    xml.Name      `xml:"methodCall"`
	MethodName string        `xml:"methodName"`
	Params     []xmlRPCParam `xml:"params>param"`
}

func (v xmlRPCValue) toGo() any {
	switch {
	case v.String != nil:
		return *v.String
	case v.Int != nil:
		n, _ := strconv.ParseInt(strings.TrimSpace(*v.Int), 10, 64)
		return n
	case v.Int2 != nil:
		n, _ := strconv.ParseInt(strings.TrimSpace(*v.Int2), 10, 64)
		return n
	case v.Boolean != nil:
		return strings.EqualFold(strings.TrimSpace(*v.Boolean), "1") || strings.EqualFold(strings.TrimSpace(*v.Boolean), "true")
	case v.Double != nil:
		f, _ := strconv.ParseFloat(strings.TrimSpace(*v.Double), 64)
		return f
	case v.Base64 != nil:
		b, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(*v.Base64))
		return string(b)
	case v.Array != nil:
		out := make([]any, 0, len(v.Array.Values))
		for _, item := range v.Array.Values {
			out = append(out, item.toGo())
		}
		return out
	case v.Struct != nil:
		out := map[string]any{}
		for _, m := range v.Struct.Members {
			out[m.Name] = m.Value.toGo()
		}
		return out
	default:
		// <value>text</value>（无类型标签）按字符串
		return ""
	}
}

// handleXMLRPC 处理 POST /rpc 的 XML-RPC 请求。
func (s *Server) handleXMLRPC(w http.ResponseWriter, r *http.Request) {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" && !isLoopbackOrigin(origin) {
		http.Error(w, "forbidden: cross-origin request", http.StatusForbidden)
		return
	}
	if strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
		http.Error(w, "forbidden: cross-site request requires --rpc-secret", http.StatusForbidden)
		return
	}
	if s.cfg.Secret == "" && r.Host != "" && !isLoopbackHostport(r.Host) {
		http.Error(w, "forbidden: non-loopback Host requires --rpc-secret", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		writeXMLRPCFault(w, -32700, "Parse error")
		return
	}
	var call xmlRPCMethodCall
	if err := xml.Unmarshal(body, &call); err != nil || strings.TrimSpace(call.MethodName) == "" {
		writeXMLRPCFault(w, -32700, "Parse error")
		return
	}
	params := make([]json.RawMessage, 0, len(call.Params))
	for _, p := range call.Params {
		raw, merr := json.Marshal(p.Value.toGo())
		if merr != nil {
			writeXMLRPCFault(w, -32602, "Invalid params")
			return
		}
		params = append(params, raw)
	}
	resp := s.dispatch(rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: call.MethodName, Params: params})
	if resp.Error != nil {
		writeXMLRPCFault(w, resp.Error.Code, resp.Error.Message)
		return
	}
	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	buf.WriteString("<methodResponse><params><param>")
	writeXMLRPCValue(&buf, resp.Result)
	buf.WriteString("</param></params></methodResponse>\n")
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

func writeXMLRPCFault(w http.ResponseWriter, code int, msg string) {
	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	buf.WriteString("<methodResponse><fault><value><struct>")
	buf.WriteString("<member><name>faultCode</name><value><i4>" + strconv.Itoa(code) + "</i4></value></member>")
	buf.WriteString("<member><name>faultString</name><value><string>")
	_ = xml.EscapeText(&buf, []byte(msg))
	buf.WriteString("</string></value></member>")
	buf.WriteString("</struct></value></fault></methodResponse>\n")
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

func writeXMLRPCValue(buf *bytes.Buffer, v any) {
	buf.WriteString("<value>")
	switch x := v.(type) {
	case nil:
		buf.WriteString("<string></string>")
	case string:
		buf.WriteString("<string>")
		_ = xml.EscapeText(buf, []byte(x))
		buf.WriteString("</string>")
	case bool:
		if x {
			buf.WriteString("<boolean>1</boolean>")
		} else {
			buf.WriteString("<boolean>0</boolean>")
		}
	case int:
		fmt.Fprintf(buf, "<i4>%d</i4>", x)
	case int64:
		fmt.Fprintf(buf, "<i4>%d</i4>", x)
	case float64:
		fmt.Fprintf(buf, "<double>%g</double>", x)
	case []any:
		buf.WriteString("<array><data>")
		for _, item := range x {
			writeXMLRPCValue(buf, item)
		}
		buf.WriteString("</data></array>")
	case []string:
		buf.WriteString("<array><data>")
		for _, item := range x {
			writeXMLRPCValue(buf, item)
		}
		buf.WriteString("</data></array>")
	case map[string]any:
		buf.WriteString("<struct>")
		for k, val := range x {
			buf.WriteString("<member><name>")
			_ = xml.EscapeText(buf, []byte(k))
			buf.WriteString("</name>")
			writeXMLRPCValue(buf, val)
			buf.WriteString("</member>")
		}
		buf.WriteString("</struct>")
	default:
		raw, _ := json.Marshal(x)
		buf.WriteString("<string>")
		_ = xml.EscapeText(buf, raw)
		buf.WriteString("</string>")
	}
	buf.WriteString("</value>")
}

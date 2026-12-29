package live

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bufbuild/protocompile"
	_ "google.golang.org/genproto/googleapis/rpc/errdetails" // error details are shown decoded
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	reflection "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"apistorm/internal/model"
	"apistorm/internal/ojson"
)

//go:embed protos
var bundled embed.FS

// Proto is a .proto file kept with a request.
type Proto struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

// spec is what is known about the services of a server.
type spec struct {
	files    *protoregistry.Files
	services []protoreflect.ServiceDescriptor
	at       time.Time
}

type specs struct {
	mu sync.Mutex
	m  map[string]*spec
}

func (c *specs) get(key string, maxAge time.Duration) *spec {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.m[key]; s != nil && (maxAge == 0 || time.Since(s.at) < maxAge) {
		return s
	}
	return nil
}

func (c *specs) put(key string, s *spec) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]*spec{}
	}
	s.at = time.Now()
	c.m[key] = s
	if len(c.m) > 50 {
		oldest := key
		for k, x := range c.m {
			if x.at.Before(c.m[oldest].at) {
				oldest = k
			}
		}
		delete(c.m, oldest)
	}
}

/* ------------------------------------------------------------ .proto files */

var importLine = regexp.MustCompile(`(?m)^\s*import\s+(?:public\s+|weak\s+)?"([^"]+)"`)

// compile reads .proto files. Uploads lose their folders, so a file is also found by the end of its import path.
func compile(ctx context.Context, protos []Proto) (*spec, error) {
	texts := map[string]string{}
	for i, p := range protos {
		if strings.TrimSpace(p.Text) == "" {
			continue
		}
		name := strings.TrimPrefix(path.Clean(strings.ReplaceAll(strings.TrimSpace(p.Name), `\`, "/")), "/")
		if name == "." {
			name = fmt.Sprintf("file%d.proto", i+1)
		}
		if _, twice := texts[name]; twice {
			return nil, model.Errf(400, "There are two .proto files named %s", name)
		}
		texts[name] = p.Text
	}
	if len(texts) == 0 {
		return nil, model.Errf(400, "Add a .proto file (or switch to server reflection)")
	}
	for _, t := range texts {
		for _, m := range importLine.FindAllStringSubmatch(t, -1) {
			want := m[1]
			if _, known := texts[want]; known {
				continue
			}
			for name, t := range texts {
				if strings.HasSuffix(want, "/"+name) {
					delete(texts, name)
					texts[want] = t
					break
				}
			}
		}
	}
	names := []string{}
	for n := range texts {
		names = append(names, n)
	}
	sort.Strings(names)
	c := protocompile.Compiler{MaxParallelism: 2, Resolver: protocompile.WithStandardImports(protocompile.ResolverFunc(func(name string) (protocompile.SearchResult, error) {
		if t, known := texts[name]; known {
			return protocompile.SearchResult{Source: strings.NewReader(t)}, nil
		}
		if b, err := bundled.ReadFile("protos/" + name); err == nil {
			return protocompile.SearchResult{Source: bytes.NewReader(b)}, nil
		}
		if fd, err := protoregistry.GlobalFiles.FindFileByPath(name); err == nil {
			return protocompile.SearchResult{Desc: fd}, nil
		}
		return protocompile.SearchResult{}, fmt.Errorf("the imported file %q is missing, please add it", name)
	}))}
	out, err := c.Compile(ctx, names...)
	if err != nil {
		return nil, model.Errf(400, "%v", err)
	}
	s := &spec{files: &protoregistry.Files{}}
	var add func(fd protoreflect.FileDescriptor) error
	add = func(fd protoreflect.FileDescriptor) error {
		if _, err := s.files.FindFileByPath(fd.Path()); err == nil {
			return nil
		}
		for i := range fd.Imports().Len() {
			if err := add(fd.Imports().Get(i).FileDescriptor); err != nil {
				return err
			}
		}
		return s.files.RegisterFile(fd)
	}
	for _, fd := range out {
		if err := add(fd); err != nil {
			return nil, model.Errf(400, "%v", err)
		}
		for i := range fd.Services().Len() {
			s.services = append(s.services, fd.Services().Get(i))
		}
	}
	return s, nil
}

/* -------------------------------------------------------------- reflection */

// reflect asks the server for its services, with the current protocol version and then the older one.
func reflect(ctx context.Context, cc *grpc.ClientConn) (*spec, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTime)
	defer cancel()
	s, err := reflectWith(ctx, cc, "grpc.reflection.v1")
	if status.Code(err) == codes.Unimplemented {
		s, err = reflectWith(ctx, cc, "grpc.reflection.v1alpha") // the same messages under another name
	}
	if status.Code(err) == codes.Unimplemented {
		return nil, model.Errf(502, "The server does not offer reflection. Add its .proto files instead (tab Proto / schema)")
	}
	if err != nil {
		return nil, model.Errf(502, "Server reflection failed: %s", explainGRPC(err))
	}
	return s, nil
}

func reflectWith(ctx context.Context, cc *grpc.ClientConn, pkg string) (*spec, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st, err := cc.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, "/"+pkg+".ServerReflection/ServerReflectionInfo")
	if err != nil {
		return nil, err
	}
	ask := func(q *reflection.ServerReflectionRequest) (*reflection.ServerReflectionResponse, error) {
		if err := st.SendMsg(q); err != nil && err != io.EOF { // EOF: the reason comes with RecvMsg
			return nil, err
		}
		r := &reflection.ServerReflectionResponse{}
		if err := st.RecvMsg(r); err != nil {
			if err == io.EOF {
				err = status.Error(codes.Unavailable, "the server ended the reflection call")
			}
			return nil, err
		}
		return r, nil
	}
	r, err := ask(&reflection.ServerReflectionRequest{MessageRequest: &reflection.ServerReflectionRequest_ListServices{ListServices: "*"}})
	if err != nil {
		return nil, err
	}
	if e := r.GetErrorResponse(); e != nil {
		return nil, status.Error(codes.Code(e.ErrorCode), e.ErrorMessage)
	}
	files := map[string]*descriptorpb.FileDescriptorProto{}
	var missing []string
	add := func(r *reflection.ServerReflectionResponse) error {
		for _, b := range r.GetFileDescriptorResponse().GetFileDescriptorProto() {
			fd := &descriptorpb.FileDescriptorProto{}
			if err := proto.Unmarshal(b, fd); err != nil {
				return fmt.Errorf("the server sent an unreadable description: %w", err)
			}
			if files[fd.GetName()] == nil {
				files[fd.GetName()] = fd
				missing = append(missing, fd.Dependency...)
			}
		}
		return nil
	}
	var names []string
	for _, x := range r.GetListServicesResponse().GetService() {
		if strings.HasPrefix(x.Name, "grpc.reflection.") {
			continue
		}
		names = append(names, x.Name)
		r, err := ask(&reflection.ServerReflectionRequest{MessageRequest: &reflection.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: x.Name}})
		if err != nil {
			return nil, err
		}
		if err := add(r); err != nil {
			return nil, err
		}
	}
	for asked := map[string]bool{}; len(missing) > 0 && len(files) < 5000; {
		name := missing[0]
		missing = missing[1:]
		if files[name] != nil || asked[name] {
			continue
		}
		asked[name] = true
		if fd, err := protoregistry.GlobalFiles.FindFileByPath(name); err == nil && strings.HasPrefix(name, "google/protobuf/") {
			files[name] = protodesc.ToFileDescriptorProto(fd)
			missing = append(missing, files[name].Dependency...)
			continue
		}
		r, err := ask(&reflection.ServerReflectionRequest{MessageRequest: &reflection.ServerReflectionRequest_FileByFilename{FileByFilename: name}})
		if err != nil {
			return nil, err
		}
		if err := add(r); err != nil { // an error reply leaves the file out: only its types are unknown then
			return nil, err
		}
	}
	set := &descriptorpb.FileDescriptorSet{}
	for _, fd := range files {
		set.File = append(set.File, fd)
	}
	reg, err := protodesc.FileOptions{AllowUnresolvable: true}.NewFiles(set)
	if err != nil {
		return nil, fmt.Errorf("the description of the server is not usable: %w", err)
	}
	s := &spec{files: reg}
	for _, n := range names {
		if d, err := reg.FindDescriptorByName(protoreflect.FullName(n)); err == nil {
			if sd, isService := d.(protoreflect.ServiceDescriptor); isService {
				s.services = append(s.services, sd)
			}
		}
	}
	return s, nil
}

/* ---------------------------------------------------------------- services */

type Method struct {
	Name            string `json:"name"`
	InputType       string `json:"inputType"`
	OutputType      string `json:"outputType"`
	ClientStreaming bool   `json:"clientStreaming"`
	ServerStreaming bool   `json:"serverStreaming"`
	Template        any    `json:"template"`
	Comment         string `json:"comment,omitempty"`
}

type Service struct {
	Name    string   `json:"name"`
	Methods []Method `json:"methods"`
}

func (s *spec) describe() []Service {
	out := []Service{}
	for _, d := range s.services {
		x := Service{Name: string(d.FullName()), Methods: []Method{}}
		for i := range d.Methods().Len() {
			m := d.Methods().Get(i)
			x.Methods = append(x.Methods, Method{Name: string(m.Name()), InputType: string(m.Input().FullName()), OutputType: string(m.Output().FullName()),
				ClientStreaming: m.IsStreamingClient(), ServerStreaming: m.IsStreamingServer(), Template: template(m.Input(), 0)})
		}
		out = append(out, x)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *spec) method(service, name string) (protoreflect.MethodDescriptor, error) {
	if service == "" || name == "" {
		return nil, model.Errf(400, "Choose a service and a method")
	}
	var names []string
	for _, d := range s.services {
		if string(d.FullName()) == service {
			if m := d.Methods().ByName(protoreflect.Name(name)); m != nil {
				return m, nil
			}
			for i := range d.Methods().Len() {
				names = append(names, string(d.Methods().Get(i).Name()))
			}
			return nil, model.Errf(400, "%s has no method %q. It has: %s", service, name, strings.Join(names, ", "))
		}
		names = append(names, string(d.FullName()))
	}
	return nil, model.Errf(400, "There is no service %q. Available: %s", service, or(strings.Join(names, ", "), "none"))
}

// template is an example of a message with every field, for the editor.
func template(d protoreflect.MessageDescriptor, depth int) any {
	switch d.FullName() {
	case "google.protobuf.Timestamp":
		return "2026-01-01T00:00:00Z"
	case "google.protobuf.Duration":
		return "1s"
	case "google.protobuf.FieldMask":
		return ""
	case "google.protobuf.Struct", "google.protobuf.Empty":
		return ojson.New()
	case "google.protobuf.Value":
		return nil
	case "google.protobuf.ListValue":
		return []any{}
	case "google.protobuf.Any":
		return ojson.Of("@type", "type.googleapis.com/package.Message")
	}
	if d.ParentFile() != nil && d.ParentFile().Path() == "google/protobuf/wrappers.proto" {
		return example(d.Fields().ByName("value"), depth)
	}
	out := ojson.New()
	if depth > 4 || d.IsPlaceholder() {
		return out
	}
	oneofs := map[protoreflect.FullName]bool{}
	for i := range d.Fields().Len() {
		f := d.Fields().Get(i)
		if o := f.ContainingOneof(); o != nil && !o.IsSynthetic() {
			if oneofs[o.FullName()] {
				continue // only one of them may be set
			}
			oneofs[o.FullName()] = true
		}
		switch {
		case f.IsMap():
			key := "key"
			switch f.MapKey().Kind() {
			case protoreflect.StringKind:
			case protoreflect.BoolKind:
				key = "true"
			default:
				key = "1"
			}
			out.Set(f.JSONName(), ojson.Of(key, example(f.MapValue(), depth)))
		case f.IsList():
			out.Set(f.JSONName(), []any{example(f, depth)})
		default:
			out.Set(f.JSONName(), example(f, depth))
		}
	}
	return out
}

func example(f protoreflect.FieldDescriptor, depth int) any {
	switch f.Kind() {
	case protoreflect.BoolKind:
		return false
	case protoreflect.StringKind, protoreflect.BytesKind:
		return ""
	case protoreflect.EnumKind:
		if f.Enum().Values().Len() == 0 {
			return json.Number("0")
		}
		return string(f.Enum().Values().Get(0).Name())
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return template(f.Message(), depth+1)
	case protoreflect.Int64Kind, protoreflect.Uint64Kind, protoreflect.Sint64Kind, protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind:
		return "0"
	}
	return json.Number("0")
}

/* ---------------------------------------------------------------- messages */

// types looks a type up in the schema of the server first and then among the built-in ones.
type types struct{ *dynamicpb.Types }

func (t types) FindMessageByName(n protoreflect.FullName) (protoreflect.MessageType, error) {
	if m, err := t.Types.FindMessageByName(n); err == nil {
		return m, nil
	}
	return protoregistry.GlobalTypes.FindMessageByName(n)
}

func (t types) FindMessageByURL(u string) (protoreflect.MessageType, error) {
	return t.FindMessageByName(protoreflect.FullName(u[strings.LastIndexByte(u, '/')+1:]))
}

func (s *spec) types() types { return types{dynamicpb.NewTypes(s.files)} }

func (s *spec) decode(d protoreflect.MessageDescriptor, text []byte) (*dynamicpb.Message, error) {
	m := dynamicpb.NewMessage(d)
	if err := (protojson.UnmarshalOptions{Resolver: s.types()}).Unmarshal(text, m); err != nil {
		// the library changes a blank in its messages from build to build
		return nil, model.Errf(400, "The message does not fit %s: %s", d.FullName(), strings.TrimPrefix(strings.ReplaceAll(err.Error(), "\u00a0", " "), "proto: "))
	}
	return m, nil
}

// encode gives JSON with every field, also those that have their default value.
func (s *spec) encode(m proto.Message) json.RawMessage {
	b, err := protojson.MarshalOptions{EmitUnpopulated: true, Resolver: s.types()}.Marshal(m)
	if err != nil {
		b, _ = json.Marshal(map[string]string{"error": "This message cannot be shown: " + strings.ReplaceAll(err.Error(), "\u00a0", " ")})
	}
	var out bytes.Buffer
	if json.Compact(&out, b) != nil {
		return b
	}
	return out.Bytes()
}

func pretty(b []byte) string {
	var out bytes.Buffer
	if json.Indent(&out, b, "", "  ") != nil {
		return string(b)
	}
	return out.String()
}

func protoKey(protos []Proto) string {
	h := sha256.New()
	for _, p := range protos {
		fmt.Fprintf(h, "%d %s%d %s", len(p.Name), p.Name, len(p.Text), p.Text)
	}
	return fmt.Sprintf("proto %x", h.Sum(nil))
}

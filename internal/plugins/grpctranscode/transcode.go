package grpctranscode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

// problemJSON writes an RFC 9457 application/problem+json response.
func problemJSON(w http.ResponseWriter, httpStatus int, title, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(httpStatus)
	body := map[string]interface{}{
		"type":   "about:blank",
		"title":  title,
		"status": httpStatus,
		"detail": detail,
	}
	_ = json.NewEncoder(w).Encode(body)
}

// transcodeRequest handles a single transcoded REST->gRPC->REST request.
func transcodeRequest(
	w http.ResponseWriter,
	r *http.Request,
	entry *routeEntry,
	pathVars map[string]string,
	headerPrefix string,
	forwardAuthHeaders bool,
	requestTimeout time.Duration,
	marshalOpts protojson.MarshalOptions,
	unmarshalOpts protojson.UnmarshalOptions,
	logger *slog.Logger,
) {
	start := time.Now()

	// Build the request message.
	reqMsg := dynamicpb.NewMessage(entry.inputDesc)

	// Read body if applicable.
	var bodyBytes []byte
	if r.Body != nil && r.ContentLength != 0 && entry.bodyField != "" {
		var err error
		bodyBytes, err = io.ReadAll(r.Body)
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				problemJSON(w, http.StatusRequestEntityTooLarge, "Request Entity Too Large", "request body exceeds size limit")
				return
			}
			problemJSON(w, http.StatusBadRequest, "Bad Request", "failed to read request body")
			return
		}
	}

	// Populate from JSON body.
	if len(bodyBytes) > 0 {
		if entry.bodyField == "*" {
			if err := unmarshalOpts.Unmarshal(bodyBytes, reqMsg); err != nil {
				problemJSON(w, http.StatusBadRequest, "Bad Request", "invalid JSON body: "+err.Error())
				return
			}
		} else {
			// Unmarshal into one field, which may be of any kind.
			fd := entry.inputDesc.Fields().ByName(protoreflect.Name(entry.bodyField))
			if fd == nil {
				problemJSON(w, http.StatusInternalServerError, "Internal Server Error",
					"body field not found in message descriptor: "+entry.bodyField)
				return
			}
			wrapped, err := json.Marshal(map[string]json.RawMessage{fd.JSONName(): bodyBytes})
			if err == nil {
				err = unmarshalOpts.Unmarshal(wrapped, reqMsg)
			}
			if err != nil {
				problemJSON(w, http.StatusBadRequest, "Bad Request", "invalid JSON body: "+err.Error())
				return
			}
		}
	}

	// Populate from path variables.
	for name, val := range pathVars {
		fd := entry.inputDesc.Fields().ByName(protoreflect.Name(name))
		if fd != nil {
			if err := setStringField(reqMsg, fd, val); err != nil {
				problemJSON(w, http.StatusBadRequest, "Bad Request", err.Error())
				return
			}
		}
	}

	// Populate from query parameters, only for fields the body and path do not
	// own. With body "*" the body owns every field that is not in the path.
	if entry.bodyField != "*" {
		for key, vals := range r.URL.Query() {
			fd := entry.inputDesc.Fields().ByName(protoreflect.Name(key))
			if fd == nil || key == entry.bodyField {
				continue
			}
			if _, inPath := pathVars[key]; inPath {
				continue
			}
			if err := setStringField(reqMsg, fd, vals...); err != nil {
				problemJSON(w, http.StatusBadRequest, "Bad Request", err.Error())
				return
			}
		}
	}

	// Build gRPC metadata from auth headers. Match the prefix case-insensitively:
	// Go canonicalizes header keys (e.g. "X-Auth-User-Id") while the configured
	// prefix is typically upper-cased ("X-AUTH-"), so a case-sensitive compare
	// would never match a header set via http.Header.Set.
	ctx := r.Context()
	if forwardAuthHeaders && headerPrefix != "" {
		lowerPrefix := strings.ToLower(headerPrefix)
		md := metadata.MD{}
		for key, vals := range r.Header {
			mdKey := strings.ToLower(key)
			if strings.HasPrefix(mdKey, lowerPrefix) {
				md[mdKey] = vals
			}
		}
		if len(md) > 0 {
			ctx = metadata.NewOutgoingContext(ctx, md)
		}
	}

	// Apply request timeout.
	if requestTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, requestTimeout)
		defer cancel()
	}

	// Invoke the gRPC method.
	respMsg := dynamicpb.NewMessage(entry.outputDesc)
	err := entry.backend.conn.Invoke(ctx, entry.grpcMethod, reqMsg, respMsg)
	latency := time.Since(start)

	if err != nil {
		st, _ := status.FromError(err)
		code := st.Code()
		httpStatus := grpcToHTTPStatus(code)

		logger.Warn("grpc call failed",
			"grpc.method", entry.grpcMethod,
			"grpc.code", code.String(),
			"http.status", httpStatus,
			"latency_ms", latency.Milliseconds(),
		)

		problemJSON(w, httpStatus, code.String(), st.Message())
		return
	}

	// Marshal response to JSON.
	respBytes, err := marshalOpts.Marshal(respMsg)
	if err != nil {
		problemJSON(w, http.StatusInternalServerError, "Internal Server Error", "failed to marshal response")
		return
	}

	logger.Info("grpc call ok",
		"grpc.method", entry.grpcMethod,
		"latency_ms", latency.Milliseconds(),
	)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(respBytes)
}

// setStringField sets a proto field from string values, converting types as
// needed. A repeated field takes every value, a single one takes the first. Maps
// and messages cannot come from a string and are ignored, as are bytes.
func setStringField(msg *dynamicpb.Message, fd protoreflect.FieldDescriptor, vals ...string) error {
	if len(vals) == 0 || fd.IsMap() {
		return nil
	}
	if !fd.IsList() {
		vals = vals[:1]
	}
	for _, val := range vals {
		v, err := parseScalar(fd, val)
		if err != nil {
			return fmt.Errorf("invalid value for %s: expected %s", fd.Name(), fd.Kind())
		}
		if !v.IsValid() {
			return nil
		}
		if fd.IsList() {
			msg.Mutable(fd).List().Append(v)
		} else {
			msg.Set(fd, v)
		}
	}
	return nil
}

// parseScalar converts a string to a value of the field's kind. The value is
// invalid (not an error) for kinds that a string cannot fill.
func parseScalar(fd protoreflect.FieldDescriptor, val string) (protoreflect.Value, error) {
	switch fd.Kind() {
	case protoreflect.StringKind:
		return protoreflect.ValueOfString(val), nil
	case protoreflect.BoolKind:
		b, err := strconv.ParseBool(val)
		return protoreflect.ValueOfBool(b), err
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		n, err := strconv.ParseInt(val, 10, 32)
		return protoreflect.ValueOfInt32(int32(n)), err
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		n, err := strconv.ParseInt(val, 10, 64)
		return protoreflect.ValueOfInt64(n), err
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		n, err := strconv.ParseUint(val, 10, 32)
		return protoreflect.ValueOfUint32(uint32(n)), err
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		n, err := strconv.ParseUint(val, 10, 64)
		return protoreflect.ValueOfUint64(n), err
	case protoreflect.FloatKind:
		f, err := strconv.ParseFloat(val, 32)
		return protoreflect.ValueOfFloat32(float32(f)), err
	case protoreflect.DoubleKind:
		f, err := strconv.ParseFloat(val, 64)
		return protoreflect.ValueOfFloat64(f), err
	case protoreflect.EnumKind:
		if ev := fd.Enum().Values().ByName(protoreflect.Name(val)); ev != nil {
			return protoreflect.ValueOfEnum(ev.Number()), nil
		}
		n, err := strconv.ParseInt(val, 10, 32)
		return protoreflect.ValueOfEnum(protoreflect.EnumNumber(n)), err
	default:
		return protoreflect.Value{}, nil
	}
}

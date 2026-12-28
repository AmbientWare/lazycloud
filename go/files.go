package lazycloud

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// File is a file a handler takes or returns. Set one of its fields.
//
// A caller may send a URL, a path in the container or base64, and Go sends a
// File as base64 or as its URL. The handler receives the content in Data
// whichever it was. A File in a function's result is saved as an artifact of
// its task, and the caller receives a URL that downloads it for an hour.
type File struct {
	Data []byte
	Path string
	URL  string
}

// ImageFile is a File that holds a PNG, JPEG or WEBP image; any other is
// refused before the handler runs. A schema tag narrows what a parameter
// takes, as in `schema:"allowed_formats=png|webp,min_size=16x16,max_size=4096x4096"`.
type ImageFile struct {
	File

	// Format, "PNG", "JPEG" or "WEBP", and the size in pixels are set on an
	// image a handler receives.
	Format string
	Width  int
	Height int
}

// Read returns the file's content, from its Data, its Path or its URL.
func (f File) Read(ctx context.Context) ([]byte, error) {
	switch {
	case f.Data != nil:
		return f.Data, nil
	case f.Path != "":
		data, err := os.ReadFile(f.Path)
		if err != nil {
			return nil, fmt.Errorf("read the file: %w", err)
		}
		return data, nil
	case f.URL != "":
		return download(ctx, f.URL)
	}
	return nil, errors.New("a File needs Data, a Path or a URL")
}

func download(ctx context.Context, address string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, fmt.Errorf("download the file: %w", err)
	}
	request.Header.Set("User-Agent", userAgent)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("download the file: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download the file: %s answered %s", request.URL.Host, response.Status)
	}
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("download the file: %w", err)
	}
	return data, nil
}

// MarshalJSON writes the form a call's argument takes: the URL, or base64.
func (f File) MarshalJSON() ([]byte, error) {
	text := f.URL
	if text == "" {
		data, err := f.Read(context.Background())
		if err != nil {
			return nil, err
		}
		text = base64.StdEncoding.EncodeToString(data)
	}
	return json.Marshal(text) //nolint:wrapcheck // Text always encodes.
}

// UnmarshalJSON reads a URL without downloading it, or base64.
func (f *File) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return fmt.Errorf("read a file: %w", err)
	}
	*f = File{}
	if isURL(text) {
		f.URL = text
		return nil
	}
	return f.decode(text)
}

func (f *File) decode(text string) error {
	text = strings.TrimSpace(text)
	if _, encoded, ok := strings.Cut(text, ";base64,"); ok {
		text = encoded
	}
	data, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return invalidInputError{message: "Input should be an existing path, a URL or base64", passing: true}
	}
	f.Data = data
	return nil
}

func isURL(text string) bool {
	parsed, err := url.Parse(text)
	return err == nil && parsed.Scheme != "" && parsed.Host != ""
}

type givenFile interface {
	receive(ctx context.Context, given string) error
}

func isFile(t reflect.Type) bool {
	return t == reflect.TypeFor[File]() || t == reflect.TypeFor[ImageFile]()
}

func (f *File) receive(ctx context.Context, given string) error {
	*f = File{}
	info, err := os.Stat(given)
	switch {
	case isURL(given):
		f.URL = given
	case err == nil && info.Mode().IsRegular():
		f.Path = given
	default:
		return f.decode(given)
	}
	data, err := f.Read(ctx)
	if err != nil {
		return invalidInputError{message: err.Error(), passing: true}
	}
	f.Data = data
	return nil
}

func (i *ImageFile) receive(ctx context.Context, given string) error {
	if err := i.File.receive(ctx, given); err != nil {
		return err
	}
	return i.inspect()
}

func (i *ImageFile) inspect() error {
	config, format, err := imageHeader(i.Data)
	if err != nil {
		return invalidInput("Input should be a PNG, JPEG or WEBP image")
	}
	i.Format, i.Width, i.Height = format, config.Width, config.Height
	return nil
}

func imageHeader(data []byte) (image.Config, string, error) {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG")):
		config, err := png.DecodeConfig(bytes.NewReader(data))
		return config, "PNG", err //nolint:wrapcheck // The caller says what it wanted.
	case bytes.HasPrefix(data, []byte("\xff\xd8")):
		config, err := jpeg.DecodeConfig(bytes.NewReader(data))
		return config, "JPEG", err //nolint:wrapcheck // The caller says what it wanted.
	case len(data) >= 30 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		width, height := webpSize(data)
		if width > 0 && height > 0 {
			return image.Config{Width: width, Height: height}, "WEBP", nil
		}
	}
	return image.Config{}, "", image.ErrFormat
}

// webpSize reads the first chunk of a WebP file, whose three kinds each hold
// the size their own way: https://developers.google.com/speed/webp/docs/riff_container
func webpSize(data []byte) (width, height int) {
	little := binary.LittleEndian
	switch string(data[12:16]) {
	case "VP8 ":
		return int(little.Uint16(data[26:]) & 0x3fff), int(little.Uint16(data[28:]) & 0x3fff)
	case "VP8L":
		bits := little.Uint32(data[21:])
		return int(bits&0x3fff) + 1, int(bits>>14&0x3fff) + 1
	case "VP8X":
		return int(little.Uint32(data[24:])&0xffffff) + 1, int(little.Uint32(data[26:])>>8) + 1
	}
	return 0, 0
}

type fileResult interface {
	link(ctx context.Context) (string, error)
}

func savingFiles(ctx context.Context) *json.Marshalers {
	return json.MarshalToFunc(func(encoder *jsontext.Encoder, file fileResult) error {
		if value := reflect.ValueOf(file); value.Kind() == reflect.Pointer && value.IsNil() {
			return encoder.WriteToken(jsontext.Null)
		}
		link, err := file.link(ctx)
		if err != nil {
			return err
		}
		return encoder.WriteToken(jsontext.String(link))
	})
}

func (f File) link(ctx context.Context) (string, error) {
	switch {
	case f.URL != "":
		return f.URL, nil
	case f.Data == nil && f.Path != "":
		return publish(ctx, Artifact{Path: f.Path})
	}
	data, err := f.Read(ctx)
	if err != nil {
		return "", err
	}
	return publish(ctx, Artifact{Reader: bytes.NewReader(data), Name: "output.bin"})
}

func (i ImageFile) link(ctx context.Context) (string, error) {
	if i.URL != "" {
		return i.URL, nil
	}
	data, err := i.Read(ctx)
	if err != nil {
		return "", err
	}
	_, format, err := imageHeader(data)
	if err != nil {
		return "", errors.New("an ImageFile holds a PNG, JPEG or WEBP image")
	}
	return publish(ctx, Artifact{Reader: bytes.NewReader(data), Name: "output." + strings.ToLower(format)})
}

var errFileWithoutTask = errors.New("a File in a result is saved as an artifact of its task, and only a function has one; return bytes or a URL")

func publish(ctx context.Context, artifact Artifact) (string, error) {
	if CurrentTaskID(ctx) == "" {
		return "", errFileWithoutTask
	}
	saved, err := artifact.Save(ctx)
	if err != nil {
		return "", err
	}
	link, err := saved.PublicURL(ctx, time.Hour)
	return link.URL, err
}

type imageLimits struct {
	formats     []string
	least, most image.Point
}

func (l *imageLimits) read(key, value string) error {
	if key == "allowed_formats" {
		for format := range strings.SplitSeq(strings.ToUpper(value), "|") {
			if format == "JPG" {
				format = "JPEG"
			}
			if !slices.Contains([]string{"PNG", "JPEG", "WEBP"}, format) {
				return fmt.Errorf("an image format is png, jpeg or webp, not %q", format)
			}
			l.formats = append(l.formats, format)
		}
		return nil
	}
	width, height, _ := strings.Cut(value, "x")
	size := image.Point{}
	var problems [2]error
	size.X, problems[0] = strconv.Atoi(width)
	size.Y, problems[1] = strconv.Atoi(height)
	if cmp.Or(problems[0], problems[1]) != nil || size.X < 1 || size.Y < 1 {
		return fmt.Errorf("the image size %q is not a width and height such as 1024x768", value)
	}
	if key == "min_size" {
		l.least = size
	} else {
		l.most = size
	}
	return nil
}

func (l *imageLimits) check(i ImageFile) error {
	switch {
	case l.formats != nil && !slices.Contains(l.formats, i.Format):
		return invalidInput("a %s image is not one of %s", i.Format, strings.Join(l.formats, ", "))
	case l.most.X > 0 && (i.Width > l.most.X || i.Height > l.most.Y):
		return invalidInput("a %dx%d image is larger than %dx%d", i.Width, i.Height, l.most.X, l.most.Y)
	case i.Width < l.least.X || i.Height < l.least.Y:
		return invalidInput("a %dx%d image is smaller than %dx%d", i.Width, i.Height, l.least.X, l.least.Y)
	}
	return nil
}

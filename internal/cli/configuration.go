package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/tailscale/hujson"
	"github.com/wanted80/chromler"
	"github.com/wanted80/chromler/internal/config"
)

func (d deployment) reference(name string, fallback []byte) ([]byte, error) {
	data, err := os.ReadFile(d.path(name))
	if errors.Is(err, os.ErrNotExist) {
		return fallback, nil
	}
	return data, err
}

type object = map[string]any

func (d deployment) schema() (object, error) {
	data, err := d.reference("config.schema.json", chromler.Schema)
	if err != nil {
		return nil, err
	}
	var v object
	if json.Unmarshal(data, &v) != nil || v["properties"] == nil {
		return nil, invalid("Invalid configuration schema.")
	}
	return v, nil
}

func field(root object, key string) (object, error) {
	for _, part := range strings.Split(key, ".") {
		props, _ := root["properties"].(object)
		root, _ = props[part].(object)
		if root == nil {
			return nil, input("Unknown configuration key: %s", key)
		}
	}
	return root, nil
}

func listKeys(out io.Writer, root object, prefix string) error {
	properties, _ := root["properties"].(object)
	for _, key := range slices.Sorted(maps.Keys(properties)) {
		value, _ := properties[key].(object)
		description, _ := value["description"].(string)
		if _, err := fmt.Fprintf(out, "%s%s\t%s\n", prefix, key, description); err != nil {
			return err
		}
		if err := listKeys(out, value, prefix+key+"."); err != nil {
			return err
		}
	}
	return nil
}

func printJSON(value any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(value)
}

// Read the content and permissions from the same descriptor. Bound the
// actual read even if another writer grows the file during validation.
func readSettings(path string) ([]byte, os.FileMode, error) {
	f, mode, err := openRegular(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, invalid("Configuration missing at %s.", path)
	}
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, config.MaxConfigBytes+1))
	if len(data) > config.MaxConfigBytes {
		return nil, 0, invalid("Configuration exceeds 256 KiB.")
	}
	return data, mode, err
}

func (d deployment) configure(o options) error {
	if o.group == "example" {
		data, err := d.reference("config.example.jsonc", chromler.Example)
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(data)
		return err
	}
	var key string
	if len(o.args) > 1 || o.group == "list" {
		schema, err := d.schema()
		if err != nil {
			return err
		}
		if o.group == "list" {
			return listKeys(os.Stdout, schema, "")
		}
		key = o.args[1]
		entry, err := field(schema, key)
		if err != nil {
			return err
		}
		if o.group == "describe" {
			return printJSON(entry)
		}
	}
	// Hold the deployment lock across Compose resolution and publication so
	// a concurrent update cannot change the image or bind mount mid-edit.
	if o.group == "get" || o.group == "set" || o.group == "unset" || o.effective {
		lock, err := d.lock()
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	managed, err := d.managed()
	if err != nil {
		return err
	}
	p, err := d.project("")
	if err != nil {
		return err
	}
	path, err := d.configMount(p)
	if err != nil {
		return err
	}
	if managed && (o.group == "set" || o.group == "unset" || o.group == "edit") {
		if err := p.requireRuntime(); err != nil {
			return err
		}
	}
	if o.group == "" {
		_, err = fmt.Println(path)
		return err
	}
	if o.group == "edit" {
		editor := os.Getenv("VISUAL")
		if editor == "" {
			editor = os.Getenv("EDITOR")
		}
		if editor == "" {
			editor = "vi"
		}
		if err = run(exec.Command(editor, path)); err != nil {
			return err
		}
		fmt.Printf("Saved %s. Run chromler validate before applying manual edits.\n", path)
		return nil
	}
	if o.group == "show" && !o.effective {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(data)
		return err
	}
	source, mode, err := readSettings(path)
	if err != nil {
		return err
	}
	if o.group == "show" || o.group == "get" {
		data, err := config.Effective(source)
		if err != nil {
			return invalid("%s", err)
		}
		return printSetting(data, key)
	}
	var value any
	if o.group == "set" {
		if json.Unmarshal([]byte(o.args[2]), &value) != nil {
			value = o.args[2]
		}
	}
	updated, err := editConfig(source, key, value, o.group == "unset")
	if err != nil {
		return err
	}
	// A replacement object can contain keys unknown to the installed image,
	// even when its parent is listed in the deployment's schema.
	if managed {
		image, err := p.image()
		if err != nil {
			return err
		}
		var target services
		if err = target.inspectTarget(image, updated); err != nil {
			return err
		}
	}
	if !bytes.Equal(source, updated) {
		if err := writeFile(path, updated, mode); err != nil {
			return err
		}
	}
	fmt.Printf("Saved %s. Run chromler apply to activate the change.\n", key)
	return nil
}

func printSetting(data []byte, key string) error {
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	if key != "" {
		for part := range strings.SplitSeq(key, ".") {
			obj, _ := value.(object)
			var ok bool
			value, ok = obj[part]
			if !ok {
				return invalid("Value is not set")
			}
		}
	}
	return printJSON(value)
}

// Patch only the named member. In particular, do not write resolved defaults
// or discard operator comments and trailing commas on a configuration change.
func editConfig(source []byte, key string, value any, remove bool) ([]byte, error) {
	doc, err := hujson.Parse(source)
	if err != nil {
		return nil, invalid("Invalid configuration: %s", err)
	}
	parts := strings.Split(key, ".")
	path := ""
	action := "add"
	for i, part := range parts {
		path += "/" + part
		if doc.Find(path) == nil {
			if remove {
				return validateEdit(source)
			}
			for j := len(parts) - 1; j > i; j-- {
				value = object{parts[j]: value}
			}
			break
		}
	}
	if remove {
		action = "remove"
	}
	patch, err := json.Marshal([]object{{"op": action, "path": path, "value": value}})
	if err != nil {
		return nil, err
	}
	if err = doc.Patch(patch); err != nil {
		return nil, invalid("Cannot edit %s: %v", key, err)
	}
	result := doc.Pack()
	if bytes.Contains(source, []byte("\r\n")) {
		result = bytes.ReplaceAll(bytes.ReplaceAll(result, []byte("\r\n"), []byte("\n")), []byte("\n"), []byte("\r\n"))
	}
	return validateEdit(result)
}

func validateEdit(result []byte) ([]byte, error) {
	if len(result) > config.MaxConfigBytes {
		return nil, invalid("The edited configuration would exceed 256 KiB.")
	}
	if _, err := config.Parse(result); err != nil {
		return nil, invalid("%s", err)
	}
	return result, nil
}

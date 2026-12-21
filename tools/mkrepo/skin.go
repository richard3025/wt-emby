package main

import (
	"archive/zip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	maxSkinManifest = 64 << 10
	maxSkinBundle   = 8 << 20
	maxSkinV3Bundle = 16 << 20
	maxSkinCover    = 32 << 10
)

var skinAssetPath = regexp.MustCompile(`^assets/[a-z0-9][a-z0-9-]{0,48}\.(svg|png|jpg|jpeg|webp|avif|woff2)$`)

func readSourceManifest(plugin, skin string) (*manifest, []byte, error) {
	if skin == "" {
		return readManifest(plugin)
	}
	if plugin != "" {
		return nil, nil, errors.New("每次指定 -plugin 或 -skin 中的一项")
	}
	b, err := os.ReadFile(filepath.Join(skin, "skin.json"))
	if err != nil {
		return nil, nil, err
	}
	m, err := readSkinManifest(b)
	if err != nil {
		return nil, nil, err
	}
	if err = checkSkinSource(skin, m.Protocol, b); err != nil {
		return nil, nil, err
	}
	return m, b, nil
}

func readSkinManifest(b []byte) (*manifest, error) {
	var m manifest
	if len(b) > maxSkinManifest || json.Unmarshal(b, &m) != nil ||
		!idRe.MatchString(m.ID) || m.ID == "builtin" || m.Name == "" || !semverRe.MatchString(m.Version) ||
		!semverRe.MatchString(m.MinServerVersion) || !slices.Contains([]int{1, 2, 3}, m.Protocol) || len(m.Entry) != 0 {
		return nil, errors.New("skin.json 需要合法的 id、name、version、minServerVersion 和受支持的协议")
	}
	return &m, nil
}

func skinNames(body []byte) (map[string]bool, string, error) {
	var m struct {
		Design struct {
			Assets map[string]string `json:"assets"`
		} `json:"design"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, "", err
	}
	files := map[string]bool{"skin.json": true}
	for _, name := range m.Design.Assets {
		name = "assets/" + name
		if !skinAssetPath.MatchString(name) {
			return nil, "", fmt.Errorf("素材名称无效：%s", name)
		}
		files[name] = true
	}
	cover := m.Design.Assets["preview"]
	if strings.HasSuffix(cover, ".webp") {
		return files, "assets/" + cover, nil
	}
	return files, "", nil
}

func skinFileLimit(protocol int, name string) uint64 {
	switch name {
	case "skin.json":
		return maxSkinManifest
	case "theme.css":
		if protocol >= 3 {
			return 128 << 10
		}
		return 16 << 10
	default:
		switch {
		case strings.HasSuffix(name, ".svg"):
			if protocol >= 3 {
				return 512 << 10
			}
			return 128 << 10
		case strings.HasSuffix(name, ".woff2"):
			return 512 << 10
		default:
			return 4 << 20
		}
	}
}

func checkSkinFiles(protocol int, body []byte, files map[string]uint64) (string, error) {
	if protocol == 1 {
		if len(files) != 1 || files["skin.json"] == 0 {
			return "", errors.New("协议 1 只接受 skin.json")
		}
		return "", nil
	}
	expected, cover, err := skinNames(body)
	if err != nil {
		return "", err
	}
	var total uint64
	for name, size := range files {
		if (!expected[name] && name != "theme.css") || size == 0 || size > skinFileLimit(protocol, name) {
			return "", fmt.Errorf("皮肤文件未声明或大小不合规：%s", name)
		}
		total += size
	}
	for name := range expected {
		if files[name] == 0 {
			return "", fmt.Errorf("缺少皮肤文件：%s", name)
		}
	}
	maxTotal := uint64(maxSkinBundle)
	maxFiles := 24
	if protocol >= 3 {
		maxTotal = maxSkinV3Bundle
		maxFiles = 64
	}
	if total > maxTotal || len(files) > maxFiles {
		return "", fmt.Errorf("皮肤包超过 %d MiB 或 %d 个文件", maxTotal>>20, maxFiles)
	}
	return cover, nil
}

func checkSkinSource(dir string, protocol int, body []byte) error {
	files := map[string]uint64{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if d.IsDir() {
			if name != "." && (protocol < 2 || name != "assets") {
				return fmt.Errorf("皮肤目录不支持 %s", name)
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("皮肤只接受普通文件：%s", name)
		}
		files[name] = uint64(info.Size())
		return nil
	})
	if err != nil {
		return err
	}
	_, err = checkSkinFiles(protocol, body, files)
	return err
}

func zipSkinManifest(entries []*zip.File) (*manifest, error) {
	files := map[string]uint64{}
	var skin *zip.File
	for _, file := range entries {
		if files[file.Name] != 0 || file.UncompressedSize64 == 0 || !file.Mode().IsRegular() {
			return nil, fmt.Errorf("皮肤 ZIP 有重复文件、空文件或非普通文件：%s", file.Name)
		}
		files[file.Name] = file.UncompressedSize64
		if file.Name == "skin.json" {
			skin = file
		}
	}
	if skin == nil || skin.UncompressedSize64 > maxSkinManifest {
		return nil, errors.New("皮肤 ZIP 的根目录需要 skin.json")
	}
	r, err := skin.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, maxSkinManifest+1))
	if err != nil {
		return nil, err
	}
	m, err := readSkinManifest(b)
	if err != nil {
		return nil, err
	}
	cover, err := checkSkinFiles(m.Protocol, b, files)
	if err != nil {
		return nil, err
	}
	if cover == "" || files[cover] > maxSkinCover {
		return m, nil
	}
	for _, file := range entries {
		if file.Name != cover {
			continue
		}
		preview, err := file.Open()
		if err != nil {
			return nil, err
		}
		defer preview.Close()
		data, err := io.ReadAll(io.LimitReader(preview, maxSkinCover+1))
		if err != nil {
			return nil, err
		}
		if len(data) <= maxSkinCover {
			m.skinCover = base64.StdEncoding.EncodeToString(data)
		}
		break
	}
	return m, nil
}

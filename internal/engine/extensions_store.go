package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ExtensionStoreFile 是持久化的已安装扩展清单（<stateDir>/extensions.json）。
type ExtensionStoreFile struct {
	Extensions []Extension `json:"extensions"`
}

func extensionStorePath(stateDir string) string {
	return filepath.Join(stateDir, "extensions.json")
}

// LoadInstalledExtensions 读取并注册 <stateDir>/extensions.json 里的扩展；返回失败信息列表。
func LoadInstalledExtensions(stateDir string) []string {
	path := extensionStorePath(stateDir)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return []string{fmt.Sprintf("读取 %s 失败: %v", path, err)}
	}
	var sf ExtensionStoreFile
	if err := json.Unmarshal(data, &sf); err != nil {
		return []string{fmt.Sprintf("%s 不是有效 JSON: %v", path, err)}
	}
	var errs []string
	for _, ext := range sf.Extensions {
		if err := RegisterExtension(ext); err != nil {
			errs = append(errs, fmt.Sprintf("扩展 %s: %v", ext.Name, err))
		}
	}
	return errs
}

func writeExtensionStore(stateDir string, sf ExtensionStoreFile) error {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		return err
	}
	path := extensionStorePath(stateDir)
	tmp, err := os.CreateTemp(stateDir, ".extensions-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmpName, 0o600)
	}
	if werr == nil {
		werr = os.Rename(tmpName, path)
	}
	if werr != nil {
		_ = os.Remove(tmpName)
		return werr
	}
	return nil
}

func readExtensionStore(stateDir string) (ExtensionStoreFile, error) {
	var sf ExtensionStoreFile
	data, err := os.ReadFile(extensionStorePath(stateDir))
	if err != nil {
		if os.IsNotExist(err) {
			return sf, nil
		}
		return sf, err
	}
	if err := json.Unmarshal(data, &sf); err != nil {
		return sf, err
	}
	return sf, nil
}

// InstallExtension 校验、注册并持久化一个扩展（同 name 覆盖）。
func InstallExtension(stateDir string, ext Extension) (Extension, error) {
	norm, err := ValidateExtension(ext)
	if err != nil {
		return ext, err
	}
	if err := RegisterExtension(norm); err != nil {
		return ext, err
	}
	sf, err := readExtensionStore(stateDir)
	if err != nil {
		return norm, err
	}
	replaced := false
	for i := range sf.Extensions {
		if sf.Extensions[i].Name == norm.Name {
			sf.Extensions[i] = norm
			replaced = true
			break
		}
	}
	if !replaced {
		sf.Extensions = append(sf.Extensions, norm)
	}
	if err := writeExtensionStore(stateDir, sf); err != nil {
		return norm, err
	}
	return norm, nil
}

// UninstallExtension 注销并从 <stateDir>/extensions.json 移除扩展；返回是否存在。
func UninstallExtension(stateDir, name string) (bool, error) {
	existed := UnregisterExtension(name)
	sf, err := readExtensionStore(stateDir)
	if err != nil {
		return existed, err
	}
	kept := sf.Extensions[:0]
	removed := false
	for _, ext := range sf.Extensions {
		if ext.Name == name {
			removed = true
			continue
		}
		kept = append(kept, ext)
	}
	sf.Extensions = kept
	if removed {
		if err := writeExtensionStore(stateDir, sf); err != nil {
			return existed, err
		}
	}
	return existed || removed, nil
}

// TestExtension 校验扩展描述并检查 command 是否可执行（绝对/相对路径看文件，裸名查 PATH）。
func TestExtension(ext Extension) (Extension, error) {
	norm, err := ValidateExtension(ext)
	if err != nil {
		return ext, err
	}
	cmd := norm.Command
	if strings.ContainsAny(cmd, `/\`) {
		fi, serr := os.Stat(cmd)
		if serr != nil {
			return norm, fmt.Errorf("扩展 command 不存在或不可访问: %w", serr)
		}
		if fi.IsDir() {
			return norm, fmt.Errorf("扩展 command 是目录: %s", cmd)
		}
		if fi.Mode().Perm()&0o111 == 0 {
			return norm, fmt.Errorf("扩展 command 没有可执行权限: %s", cmd)
		}
		return norm, nil
	}
	if _, lerr := exec.LookPath(cmd); lerr != nil {
		return norm, fmt.Errorf("扩展 command 不在 PATH 中: %s", cmd)
	}
	return norm, nil
}

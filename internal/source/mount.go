package source

import "fmt"

// MountKind 描述源目录所在文件系统的挂载类型。
type MountKind string

const (
	MountLocal   MountKind = "local"   // 本地文件系统（ext4/xfs/btrfs/overlayfs 等）
	MountNFS     MountKind = "nfs"     // NFS / NFSv4 网络挂载
	MountCIFS    MountKind = "cifs"    // SMB / CIFS 网络挂载
	MountFUSE    MountKind = "fuse"    // FUSE 用户态文件系统（rclone/sshfs 等）
	Mount9P      MountKind = "9p"      // 9p 文件系统（常见于虚拟机共享目录）
	MountUnknown MountKind = "unknown" // 未知类型，保守按远程挂载处理
)

// MountInfo 是源目录挂载类型检测结果。
type MountInfo struct {
	Kind   MountKind // 挂载类型
	Remote bool      // 是否按远程网络挂载处理
	Magic  uint64    // statfs 文件系统 magic（0 表示不可获取）
	Err    error     // statfs 探测错误（nil 表示探测成功或平台不支持探测）
}

// Linux statfs 文件系统 magic 编号。
const (
	fsMagicNFS    = 0x6969
	fsMagicCIFS   = 0xFF534D42
	fsMagicSMB2   = 0xFE534D42
	fsMagicFUSE   = 0x65735546
	fsMagic9P     = 0x01021997
	fsMagicExt4   = 0xEF53
	fsMagicXFS    = 0x58465342
	fsMagicBtrfs  = 0x9123683E
	fsMagicTmpfs  = 0x01021994
	fsMagicOver   = 0x794C7630
	fsMagicSquash = 0x73717368
	fsMagicZFS    = 0x2FC12FC1
)

// String 返回用于日志与测试结果展示的中文描述。
func (m MountInfo) String() string {
	switch m.Kind {
	case MountLocal:
		return "本地文件系统"
	case MountNFS:
		return "NFS 远程挂载"
	case MountCIFS:
		return "SMB/CIFS 远程挂载"
	case MountFUSE:
		return "FUSE 远程挂载"
	case Mount9P:
		return "9p 共享挂载"
	default:
		if m.Magic != 0 {
			return fmt.Sprintf("未知文件系统 (magic 0x%x)", m.Magic)
		}
		return "未知文件系统"
	}
}

// classifyFSMagic 根据 statfs magic 归类挂载类型。
// 已知本地文件系统归为本地；已知网络类型归为远程；未知类型保守按远程处理。
func classifyFSMagic(magic uint64) MountInfo {
	switch magic {
	case fsMagicNFS:
		return MountInfo{Kind: MountNFS, Remote: true, Magic: magic}
	case fsMagicCIFS, fsMagicSMB2:
		return MountInfo{Kind: MountCIFS, Remote: true, Magic: magic}
	case fsMagicFUSE:
		return MountInfo{Kind: MountFUSE, Remote: true, Magic: magic}
	case fsMagic9P:
		return MountInfo{Kind: Mount9P, Remote: true, Magic: magic}
	case fsMagicExt4, fsMagicXFS, fsMagicBtrfs, fsMagicTmpfs, fsMagicOver, fsMagicSquash, fsMagicZFS:
		return MountInfo{Kind: MountLocal, Remote: false, Magic: magic}
	default:
		return MountInfo{Kind: MountUnknown, Remote: true, Magic: magic}
	}
}

// IsRemoteStaleError 仅在远程挂载上把断联类错误判定为挂载失效，
// 避免把本地磁盘的 EIO 等错误误报为网络挂载故障。
func IsRemoteStaleError(remote bool, err error) bool {
	return remote && isStaleMountError(err)
}

// DetectMountInfo 检测指定本地路径的挂载类型。
// statfs 探测失败时保留错误：失效类错误按远程挂载处理，避免已断联的 NFS/SMB 被降级为本地磁盘而绕过失效中止；
// 平台不支持探测（非 Linux）时按本地处理。
func DetectMountInfo(path string) MountInfo {
	magic, err := statfsType(path)
	if err != nil {
		return MountInfo{Kind: MountUnknown, Remote: isStaleMountError(err), Err: err}
	}
	if magic == 0 {
		return MountInfo{Kind: MountLocal, Remote: false}
	}
	return classifyFSMagic(magic)
}

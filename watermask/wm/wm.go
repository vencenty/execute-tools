package wm

import (
    "bufio"
    "context"
    "errors"
    "fmt"
    "log"
    "os"
    "os/exec"
    "path/filepath"
    "runtime"
    "strconv"
    "strings"
    "sync"
    "time"
)

// Options 定义水印处理的可配置项
type Options struct {
    SourceDir              string
    OutputDir              string
    Color                  string
    MarginPercent          float64
    FontSizePercentOfShort float64
    OnProgress             func(stats Stats, currentIn string, currentOut string)
    Ctx                    context.Context
    SkipExisting           bool
    // 字体与风格
    FontPath    string  // 可选，指定 TTF/OTF 路径
    StrokeColor string  // e.g. "rgba(0,0,0,0.65)"
    StrokeWidth int     // e.g. 2
    Kerning     float64 // e.g. 4
    // 使用 TIFF 文字叠加而非 annotate（更便于定制特效）
    UseTIFFOverlay bool
    // 日期格式选择
    DateFormat string // "slash" (2021/01/01), "dash" (2021-01-01), "space" (2021 01 01), "digital" (数码管风格)
    // 性能优化选项
    MaxConcurrency int    // 最大并发数，0 表示不限制，默认为 CPU 数量
    BatchSize      int    // 批处理大小，默认 100
    PreloadExif    bool   // 预加载 EXIF 数据以减少 I/O
}

// Stats 处理统计
type Stats struct {
    Total     int
    Processed int
    Skipped   int
    Failed    int
}

// ValidateEnvironment 检查外部依赖
func ValidateEnvironment() error {
    if _, err := exec.LookPath("exiftool"); err != nil {
        return errors.New("未找到 exiftool，可通过 brew install exiftool 安装")
    }
    if _, err := exec.LookPath("identify"); err != nil {
        return errors.New("未找到 ImageMagick 的 identify，可通过 brew install imagemagick 安装")
    }
    if _, err := exec.LookPath("convert"); err != nil {
        return errors.New("未找到 ImageMagick 的 convert，可通过 brew install imagemagick 安装")
    }
    return nil
}

// ImageTask 图片处理任务
type ImageTask struct {
    SourcePath string
    OutputPath string
    RelPath    string
    IsHEIC     bool
}

// ProcessDir 批量处理目录中的图片，加日期水印（优化版本）
func ProcessDir(opts Options) (Stats, error) {
    if opts.SourceDir == "" {
        return Stats{}, errors.New("SourceDir 不能为空")
    }
    if opts.OutputDir == "" {
        opts.OutputDir = "output"
    }

    // 设置默认值
    if opts.MaxConcurrency <= 0 {
        opts.MaxConcurrency = runtime.NumCPU()
    }
    if opts.BatchSize <= 0 {
        opts.BatchSize = 100
    }

    stats := &Stats{}
    var mu sync.Mutex // 保护 stats

    ctx := opts.Ctx
    if ctx == nil {
        ctx = context.Background()
    }

    // 阶段 1：收集所有图片文件任务
    var tasks []ImageTask
    log.Printf("正在扫描图片文件...")
    
    err := filepath.WalkDir(opts.SourceDir, func(path string, d os.DirEntry, walkErr error) error {
        if walkErr != nil { 
            log.Printf("遍历错误: %v", walkErr)
            return nil 
        }
        if d.IsDir() || !isImageFile(path) {
            return nil
        }

        // 计算输出路径
        rel, _ := filepath.Rel(opts.SourceDir, path)
        ext := strings.ToLower(filepath.Ext(path))
        isHEIC := ext == ".heic" || ext == ".heif"
        
        outRel := rel
        if isHEIC {
            outRel = replaceExtWithJPG(rel)
        }
        outPath := filepath.Join(opts.OutputDir, outRel)

        // 断点续跑检查
        if opts.SkipExisting {
            if _, statErr := os.Stat(outPath); statErr == nil {
                mu.Lock()
                stats.Processed++
                mu.Unlock()
                return nil
            }
        }

        tasks = append(tasks, ImageTask{
            SourcePath: path,
            OutputPath: outPath,
            RelPath:    rel,
            IsHEIC:     isHEIC,
        })
        
        return nil
    })
    
    if err != nil {
        return *stats, err
    }

    // 更新总数
    mu.Lock()
    stats.Total = stats.Processed + len(tasks) // 已跳过的 + 待处理的
    mu.Unlock()
    
    if opts.OnProgress != nil {
        opts.OnProgress(*stats, "", "")
    }

    if len(tasks) == 0 {
        log.Printf("没有需要处理的图片")
        return *stats, nil
    }

    log.Printf("发现 %d 个图片文件，开始并发处理（最大并发数: %d）", len(tasks), opts.MaxConcurrency)

    // 阶段 2：并发处理图片
    taskCh := make(chan ImageTask, opts.BatchSize)
    var wg sync.WaitGroup

    // 启动工作协程
    for i := 0; i < opts.MaxConcurrency; i++ {
        wg.Add(1)
        go func(workerID int) {
            defer wg.Done()
            for task := range taskCh {
                if ctx.Err() != nil {
                    return
                }
                processImageTask(task, opts, stats, &mu)
            }
        }(i)
    }

    // 发送任务
    go func() {
        defer close(taskCh)
        for _, task := range tasks {
            select {
            case taskCh <- task:
            case <-ctx.Done():
                return
            }
        }
    }()

    wg.Wait()

    if ctx.Err() != nil {
        return *stats, context.Canceled
    }
    
    return *stats, nil
}

// processImageTask 处理单个图片任务
func processImageTask(task ImageTask, opts Options, stats *Stats, mu *sync.Mutex) {
    path := task.SourcePath
    outPath := task.OutputPath
    
    // 读取拍摄日期
    dateStr, hasDate, err := readShootDate(path)
    if err != nil {
        log.Printf("读取拍摄时间失败，跳过: file=%s, err=%v", path, err)
        mu.Lock()
        stats.Skipped++
        if opts.OnProgress != nil { opts.OnProgress(*stats, path, "") }
        mu.Unlock()
        return
    }
    if !hasDate {
        log.Printf("无拍摄时间，跳过: file=%s", path)
        mu.Lock()
        stats.Skipped++
        if opts.OnProgress != nil { opts.OnProgress(*stats, path, "") }
        mu.Unlock()
        return
    }

    // HEIC 转换
    inForWM := path
    var tmpToRemove string
    if task.IsHEIC {
        tmp, err := convertToJPG(path)
        if err != nil {
            log.Printf("HEIC 转 JPG 失败，跳过: file=%s, err=%v", path, err)
            mu.Lock()
            stats.Skipped++
            if opts.OnProgress != nil { opts.OnProgress(*stats, path, "") }
            mu.Unlock()
            return
        }
        inForWM = tmp
        tmpToRemove = tmp
        defer func() { 
            if tmpToRemove != "" { 
                _ = os.Remove(tmpToRemove) 
            } 
        }()
    }

    // 读取图片尺寸
    width, height, err := readImageSize(inForWM)
    if err != nil {
        log.Printf("获取尺寸失败，跳过: file=%s, err=%v", path, err)
        mu.Lock()
        stats.Skipped++
        if opts.OnProgress != nil { opts.OnProgress(*stats, path, "") }
        mu.Unlock()
        return
    }

    // 计算水印参数
    shortSide := float64(minInt(width, height))
    pointSize := int(shortSide * (opts.FontSizePercentOfShort / 100.0))
    if pointSize < 8 { pointSize = 8 }

    marginX := int(float64(width) * (opts.MarginPercent / 100.0))
    marginY := int(float64(height) * (opts.MarginPercent / 100.0))

    // 创建输出目录
    if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
        log.Printf("创建输出目录失败: dir=%s, err=%v", filepath.Dir(outPath), err)
        mu.Lock()
        stats.Failed++
        if opts.OnProgress != nil { opts.OnProgress(*stats, path, outPath) }
        mu.Unlock()
        return
    }

    // 格式化日期
    dateToDraw := formatDateWithStyle(dateStr, opts.DateFormat)

    // 加水印
    if opts.UseTIFFOverlay {
        overlay, errGen := GenerateDateOverlayTIFF(dateToDraw, opts.Color, pointSize, opts)
        if errGen != nil {
            log.Printf("生成TIFF叠加失败: file=%s, err=%v", path, errGen)
            mu.Lock()
            stats.Failed++
            if opts.OnProgress != nil { opts.OnProgress(*stats, path, outPath) }
            mu.Unlock()
            return
        }
        defer os.Remove(overlay)
        if errCmp := compositeOverlay(inForWM, outPath, overlay, marginX, marginY); errCmp != nil {
            log.Printf("叠加TIFF失败: file=%s, err=%v", path, errCmp)
            mu.Lock()
            stats.Failed++
            if opts.OnProgress != nil { opts.OnProgress(*stats, path, outPath) }
            mu.Unlock()
            return
        }
    } else if err := drawDateWatermark(inForWM, outPath, dateToDraw, opts.Color, pointSize, marginX, marginY, opts); err != nil {
        log.Printf("加水印失败: file=%s, err=%v", path, err)
        mu.Lock()
        stats.Failed++
        if opts.OnProgress != nil { opts.OnProgress(*stats, path, outPath) }
        mu.Unlock()
        return
    }

    // 成功
    mu.Lock()
    stats.Processed++
    log.Printf("加水印成功: %s -> %s, 日期=%s", path, outPath, dateStr)
    if opts.OnProgress != nil { opts.OnProgress(*stats, path, outPath) }
    mu.Unlock()
}

func isImageFile(path string) bool {
    ext := strings.ToLower(filepath.Ext(path))
    switch ext {
    case ".jpg", ".jpeg", ".png", ".webp", ".tif", ".tiff", ".gif", ".bmp", ".heic", ".heif":
        return true
    default:
        return false
    }
}

func readShootDate(path string) (string, bool, error) {
    // 优先 DateTimeOriginal，其次 CreateDate/ModifyDate
    // exiftool -s -s -s -DateTimeOriginal -CreateDate -ModifyDate file
    cmd := exec.Command("exiftool", "-s", "-s", "-s", "-DateTimeOriginal", "-CreateDate", "-ModifyDate", path)
    output, err := cmd.Output()
    if err != nil {
        return "", false, err
    }
    scanner := bufio.NewScanner(strings.NewReader(string(output)))
    for scanner.Scan() {
        line := strings.TrimSpace(scanner.Text())
        if line == "" {
            continue
        }
        // 期望格式: 2006:01:02 15:04:05 或变体
        date := extractYMD(line)
        if date != "" {
            return date, true, nil
        }
    }
    return "", false, nil
}

func extractYMD(exifDate string) string {
    // 常见格式: YYYY:MM:DD HH:MM:SS, 或 YYYY-MM-DDTHH:MM:SSZ 等
    s := strings.TrimSpace(exifDate)
    if len(s) < 10 {
        return ""
    }
    // 替换分隔符，统一提取前10位
    s = strings.ReplaceAll(s, "-", ":")
    s = strings.ReplaceAll(s, "/", ":")
    ymd := s[:10]
    parts := strings.Split(ymd, ":")
    if len(parts) != 3 {
        return ""
    }
    year, month, day := parts[0], parts[1], parts[2]
    if len(year) != 4 || len(month) != 2 || len(day) != 2 {
        return ""
    }
    return fmt.Sprintf("%s/%s/%s", year, month, day)
}

// formatDateWithStyle 根据选择的格式样式格式化日期
func formatDateWithStyle(date string, format string) string {
    if date == "" {
        return ""
    }
    
    // 解析 YYYY/MM/DD 格式
    parts := strings.Split(date, "/")
    if len(parts) != 3 {
        return date // 返回原始格式
    }
    year, month, day := parts[0], parts[1], parts[2]
    
    switch format {
    case "dash":
        return fmt.Sprintf("%s-%s-%s", year, month, day)
    case "space":
        return fmt.Sprintf("%s %s %s", year, month, day)
    case "digital":
        // 数码管风格：'YY MM DD（保持固定格式）
        if len(year) >= 2 {
            yy := year[len(year)-2:]
            return fmt.Sprintf("'%s  %s  %s", yy, month, day)
        }
        return fmt.Sprintf("'%s  %s  %s", year, month, day)
    case "slash":
        fallthrough
    default:
        return date // 默认保持 YYYY/MM/DD 格式
    }
}

func readImageSize(path string) (int, int, error) {
    // identify -format "%w %h" file
    cmd := exec.Command("identify", "-format", "%w %h", path)
    out, err := cmd.Output()
    if err != nil {
        return 0, 0, err
    }
    fields := strings.Fields(strings.TrimSpace(string(out)))
    if len(fields) != 2 {
        return 0, 0, fmt.Errorf("identify 输出异常: %s", string(out))
    }
    w, err := strconv.Atoi(fields[0])
    if err != nil {
        return 0, 0, err
    }
    h, err := strconv.Atoi(fields[1])
    if err != nil {
        return 0, 0, err
    }
    return w, h, nil
}

// CheckFontAvailable 检查 ImageMagick 中是否可用包含关键字的字体，返回是否存在与首个字体的 glyphs 路径
func CheckFontAvailable(keyword string) (bool, string, error) {
    if strings.TrimSpace(keyword) == "" {
        return false, "", errors.New("keyword 不能为空")
    }
    // 使用 convert -list font 列出字体
    cmd := exec.Command("convert", "-list", "font")
    out, err := cmd.Output()
    if err != nil {
        return false, "", fmt.Errorf("列出字体失败: %v", err)
    }
    lines := strings.Split(string(out), "\n")
    kw := strings.ToLower(keyword)
    inBlock := false
    for _, ln := range lines {
        l := strings.TrimSpace(ln)
        low := strings.ToLower(l)
        if strings.HasPrefix(low, "font:") || strings.HasPrefix(low, "family:") {
            // 检测到新的字体块起始；如果包含关键字则标记
            inBlock = strings.Contains(low, strings.ToLower(kw))
        }
        if inBlock && strings.HasPrefix(low, "glyphs:") {
            // 解析 glyphs 路径
            parts := strings.SplitN(l, ":", 2)
            if len(parts) == 2 {
                return true, strings.TrimSpace(parts[1]), nil
            }
            return true, "", nil
        }
    }
    return false, "", nil
}

// convertToJPG 使用 ImageMagick 将任意格式转为临时 JPG 文件，返回临时文件路径
func convertToJPG(inPath string) (string, error) {
    tmpDir := os.TempDir()
    tmpPath := filepath.Join(tmpDir, fmt.Sprintf("wm_%d.jpg", timeNowUnixNano()))
    args := []string{inPath, "-auto-orient", "-quality", "92", tmpPath}
    cmd := exec.Command("convert", args...)
    if out, err := cmd.CombinedOutput(); err != nil {
        return "", fmt.Errorf("convert jpg 失败: %v, 输出: %s", err, string(out))
    }
    return tmpPath, nil
}

// replaceExtWithJPG 将路径的扩展名替换为 .jpg
func replaceExtWithJPG(rel string) string {
    ext := filepath.Ext(rel)
    return strings.TrimSuffix(rel, ext) + ".jpg"
}

// timeNowUnixNano 提出成函数便于测试
func timeNowUnixNano() int64 { return time.Now().UnixNano() }

func drawDateWatermark(inPath, outPath, date, color string, pointSize, marginX, marginY int, extra ...Options) error {
    // convert in -gravity southeast -fill color -pointsize N -annotate +x+y "date" out
    args := []string{inPath, "-gravity", "southeast"}
    // 附加风格参数
    if len(extra) > 0 {
        opt := extra[0]
        if strings.TrimSpace(opt.FontPath) != "" {
            args = append(args, "-font", opt.FontPath)
        }
        if opt.Kerning != 0 {
            args = append(args, "-kerning", fmt.Sprintf("%g", opt.Kerning))
        }
        if strings.TrimSpace(opt.StrokeColor) != "" && opt.StrokeWidth > 0 {
            args = append(args, "-stroke", opt.StrokeColor, "-strokewidth", strconv.Itoa(opt.StrokeWidth))
        }
    }
    args = append(args,
        "-fill", color,
        "-pointsize", strconv.Itoa(pointSize),
        "-annotate", fmt.Sprintf("+%d+%d", maxInt(marginX, 0), maxInt(marginY, 0)),
        date,
        outPath,
    )
    cmd := exec.Command("convert", args...)
    if out, err := cmd.CombinedOutput(); err != nil {
        return fmt.Errorf("convert 失败: %v, 输出: %s", err, string(out))
    }
    return nil
}

// generateDateOverlayTIFF 生成一张透明背景的日期文字 TIFF，用于叠加合成
func GenerateDateOverlayTIFF(date, color string, pointSize int, opt Options) (string, error) {
    tmp := filepath.Join(os.TempDir(), fmt.Sprintf("wm_overlay_%d.tiff", timeNowUnixNano()))
    args := []string{
        "-size", fmt.Sprintf("%dx%d", pointSize*10, pointSize*3), // 充足画布
        "xc:none", // 透明背景
    }
    if strings.TrimSpace(opt.FontPath) != "" {
        args = append(args, "-font", opt.FontPath)
    }
    if opt.Kerning != 0 {
        args = append(args, "-kerning", fmt.Sprintf("%g", opt.Kerning))
    }
    if strings.TrimSpace(opt.StrokeColor) != "" && opt.StrokeWidth > 0 {
        args = append(args, "-stroke", opt.StrokeColor, "-strokewidth", strconv.Itoa(opt.StrokeWidth))
    }
    args = append(args,
        "-fill", color,
        "-gravity", "center",
        "-pointsize", strconv.Itoa(pointSize),
        "-annotate", "+0+0", date,
        tmp,
    )
    cmd := exec.Command("convert", args...)
    if out, err := cmd.CombinedOutput(); err != nil {
        return "", fmt.Errorf("生成 overlay 失败: %v, 输出: %s", err, string(out))
    }
    return tmp, nil
}

// compositeOverlay 将 overlay 叠加到输入图右下角（考虑边距）
func compositeOverlay(inPath, outPath, overlay string, marginX, marginY int) error {
    args := []string{
        inPath,
        overlay,
        "-gravity", "southeast",
        "-geometry", fmt.Sprintf("+%d+%d", maxInt(marginX, 0), maxInt(marginY, 0)),
        "-compose", "over",
        "-composite",
        outPath,
    }
    cmd := exec.Command("convert", args...)
    if out, err := cmd.CombinedOutput(); err != nil {
        return fmt.Errorf("合成失败: %v, 输出: %s", err, string(out))
    }
    return nil
}

func minInt(a, b int) int {
    if a < b {
        return a
    }
    return b
}

func maxInt(a, b int) int {
    if a > b {
        return a
    }
    return b
}




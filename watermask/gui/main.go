package main

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"tools/watermask/wm"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/data/binding"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"
)

func main() {
	a := app.NewWithID("com.photokits.watermark")
	w := a.NewWindow("批量照片日期水印")
	w.Resize(fyne.NewSize(720, 420))

	// Inputs
	srcEntry := widget.NewEntry()
	srcEntry.SetPlaceHolder("选择源图片目录…")
	chooseSrcBtn := widget.NewButton("选择源目录", func() {
		d := dialog.NewFolderOpen(func(uri fyne.ListableURI, err error) {
			if err != nil {
				dialog.ShowError(err, w)
				return
			}
			if uri != nil {
				srcEntry.SetText(uri.Path())
			}
		}, w)
		d.Show()
	})

	outEntry := widget.NewEntry()
	outEntry.SetText("output")
	chooseOutBtn := widget.NewButton("选择输出目录", func() {
		d := dialog.NewFolderOpen(func(uri fyne.ListableURI, err error) {
			if err != nil {
				dialog.ShowError(err, w)
				return
			}
			if uri != nil {
				outEntry.SetText(uri.Path())
			}
		}, w)
		d.Show()
	})

	// 颜色拾取（默认 rgba(255,77,79,0.92)）
	selectedColor := color.NRGBA{R: 255, G: 152, B: 0, A: 255}
	colorPreview := canvas.NewRectangle(selectedColor)
	colorPreview.SetMinSize(fyne.NewSize(40, 24))
	colorLabel := widget.NewLabel(cssFromNRGBA(selectedColor))
	pickColorBtn := widget.NewButton("选择颜色", func() {
		dlg := dialog.NewColorPicker("选择颜色", "", func(c color.Color) {
			// OnChanged 回调：更新选中颜色
			if c == nil {
				return
			}
			// 转为 NRGBA 以便获取 A 通道
			r, g, b, a := c.RGBA()
			selectedColor = color.NRGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: uint8(a >> 8)}
			colorPreview.FillColor = selectedColor
			colorPreview.Refresh()
			colorLabel.SetText(cssFromNRGBA(selectedColor))
			// 颜色改变时也需要更新预览（后面定义 updatePreview 时再处理）
		}, w)
		dlg.Advanced = true
		dlg.Show()
	})
	colorRow := container.NewHBox(colorPreview, pickColorBtn, colorLabel)

	// 隐藏边距与字体百分比输入，使用默认值（Margin=5, FontPercent=3.5）
	const defaultMargin = 5.0
	const defaultFontPercent = 3.5

	// 移除并发设置（改回顺序处理）
	statusBind := binding.NewString()
	_ = statusBind.Set("准备就绪")
	statusLabel := widget.NewLabelWithData(statusBind)
	// 预置风格：系统默认/数码管
	styleSelect := widget.NewRadioGroup([]string{"系统默认", "数码管(TIFF)"}, nil)
	styleSelect.SetSelected("系统默认")

	// 日期格式选择
	dateFormatSelect := widget.NewSelect([]string{"2021/01/01", "2021-01-01", "2021 01 01"}, nil)
	dateFormatSelect.SetSelected("2021/01/01") // 默认为斜杠格式
	fontPath := binding.NewString()            // 可选字体路径（未来扩展）
	// 预览临时文件路径（TIFF 叠加用），用于下一次切换时清理
	var previewOverlayPath string

	// 预览容器：默认用文本，数码管风格切换为TIFF叠加渲染的图片
	previewText := canvas.NewText("2024/07/30", selectedColor)
	previewText.TextSize = 18
	previewCenter := container.NewCenter(previewText)
	previewBox := container.NewMax(previewCenter)

	// 定义预览更新函数的占位符，将在后面重新定义
	var updatePreview func()

	// 更新预览函数（重新定义）
	updatePreview = func() {
		// 根据日期格式生成预览文本
		var previewDate string
		var previewDateFormatted string

		// 获取当前选择的日期格式
		currentDateFormat := dateFormatSelect.Selected
		if currentDateFormat == "" {
			currentDateFormat = "2021/01/01" // 默认值
		}

		switch currentDateFormat {
		case "2021-01-01":
			previewDate = "2024-07-30"
		case "2021 01 01":
			previewDate = "2024 07 30"
		default: // "2021/01/01"
			previewDate = "2024/07/30"
		}

		// 根据风格确定最终的预览格式
		currentStyle := styleSelect.Selected
		if currentStyle == "" {
			currentStyle = "系统默认" // 默认值
		}

		switch currentStyle {
		case "系统默认":
			// 系统默认风格使用用户选择的日期格式
			previewDateFormatted = previewDate
			previewText.Text = previewDateFormatted
			previewText.TextSize = 18
			previewText.Color = selectedColor
			previewCenter = container.NewCenter(previewText)
			previewBox.Objects = []fyne.CanvasObject{previewCenter}
			previewBox.Refresh()
			// 清理上一次的临时预览文件
			if previewOverlayPath != "" {
				_ = os.Remove(previewOverlayPath)
				previewOverlayPath = ""
			}
		case "数码管", "数码管(TIFF)":
			// 数码管风格：如果用户选择了日期格式，先按格式转换，再转为数码管格式
			var digitalDate string

			// 模拟格式化过程：先将 2024/07/30 按用户格式转换，再转为数码管格式
			switch currentDateFormat {
			case "2021-01-01":
				// 横杠格式转数码管：2024-07-30 -> '24  07  30
				digitalDate = "'24  07  30"
			case "2021 01 01":
				// 空格格式转数码管：2024 07 30 -> '24  07  30
				digitalDate = "'24  07  30"
			default: // "2021/01/01"
				// 斜杠格式转数码管：2024/07/30 -> '24  07  30
				digitalDate = "'24  07  30"
			}

			// 使用固定字体生成TIFF叠加作为预览
			colorCSS := cssFromNRGBA(selectedColor)
			// 与生产一致的默认字体比例（仅预览使用参考短边）
			const defaultFontPercent = 3.5
			const previewShortSide = 1000
			pointSize := int(float64(previewShortSide) * (defaultFontPercent / 100.0))

			// 根据用户的日期格式选择确定 DateFormat 参数
			var dateFormat string
			switch currentDateFormat {
			case "2021-01-01":
				dateFormat = "dash"
			case "2021 01 01":
				dateFormat = "space"
			default: // "2021/01/01"
				dateFormat = "slash"
			}

			opt := wm.Options{
				FontPath:    "/Users/yanchengtian/Workspace/MyProjects/photo-kits/tools/fonts/DSEG7-Classic/DSEG7Classic-Bold.ttf",
				StrokeColor: "rgba(0,0,0,0.65)",
				StrokeWidth: 2,
				Kerning:     4,
				DateFormat:  dateFormat, // 使用用户选择的日期格式
			}

			// 使用 formatDateWithStyle 函数来格式化预览日期
			// 直接使用数码管预览文本，因为数码管风格需要特殊处理
			formattedDate := digitalDate
			overlayPath, err := wm.GenerateDateOverlayTIFF(formattedDate, colorCSS, pointSize, opt)
			if err != nil {
				// 出错则退回文本预览
				previewText.Text = digitalDate
				previewText.TextSize = 22
				previewText.Color = selectedColor
				previewCenter = container.NewCenter(previewText)
				previewBox.Objects = []fyne.CanvasObject{previewCenter}
				previewBox.Refresh()
				return
			}
			// 替换并清理旧的临时文件
			if previewOverlayPath != "" {
				_ = os.Remove(previewOverlayPath)
			}
			previewOverlayPath = overlayPath
			previewImg := canvas.NewImageFromFile(overlayPath)
			previewImg.FillMode = canvas.ImageFillContain
			previewImg.SetMinSize(fyne.NewSize(180, 60))
			previewBox.Objects = []fyne.CanvasObject{container.NewCenter(previewImg)}
			previewBox.Refresh()
		}
	}

	// 在 updatePreview 定义后再设置事件处理函数
	styleSelect.OnChanged = func(s string) {
		updatePreview()
	}

	dateFormatSelect.OnChanged = func(selected string) {
		updatePreview()
	}

	// 重新设置颜色变化回调
	pickColorBtn.OnTapped = func() {
		dlg := dialog.NewColorPicker("选择颜色", "", func(c color.Color) {
			if c == nil {
				return
			}
			r, g, b, a := c.RGBA()
			selectedColor = color.NRGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: uint8(a >> 8)}
			colorPreview.FillColor = selectedColor
			colorPreview.Refresh()
			colorLabel.SetText(cssFromNRGBA(selectedColor))
			updatePreview() // 现在可以安全调用了
		}, w)
		dlg.Advanced = true
		dlg.Show()
	}

	// 使用数据绑定的进度条，便于后台线程安全更新
	progressBind := binding.NewFloat()
	_ = progressBind.Set(0)
	progress := widget.NewProgressBarWithData(progressBind)
	progress.Hide()

	// 日志视图（使用数据绑定，支持跨 goroutine 安全更新）
	logBind := binding.NewString()
	_ = logBind.Set("")
	logView := widget.NewMultiLineEntry()
	logView.Bind(logBind)
	logView.SetPlaceHolder("日志输出…")
	logView.Wrapping = fyne.TextWrapWord
	logView.SetMinRowsVisible(16)

	runBtn := widget.NewButton("开始处理", nil)
	stopBtn := widget.NewButton("停止处理", nil)
	checkBtn := widget.NewButton("检查依赖", nil)

	stopBtn.Disable()
	var working int32

	runBtn.OnTapped = func() {
		src := strings.TrimSpace(srcEntry.Text)
		if src == "" {
			dialog.ShowInformation("提示", "请选择源目录", w)
			return
		}
		out := strings.TrimSpace(outEntry.Text)
		if out == "" {
			out = "output"
		}
		colorCSS := cssFromNRGBA(selectedColor)

		margin := defaultMargin
		fontPercent := defaultFontPercent

		// 检查并发
		if !atomic.CompareAndSwapInt32(&working, 0, 1) {
			dialog.ShowInformation("提示", "正在处理，请稍候…", w)
			return
		}

		// 检查依赖
		if err := wm.ValidateEnvironment(); err != nil {
			dialog.ShowError(err, w)
			atomic.StoreInt32(&working, 0)
			return
		}

		// UI 初始化
		progress.SetValue(0)
		progress.Show()
		_ = statusBind.Set("处理中…")
		_ = logBind.Set("")
		stopBtn.Enable()
		runBtn.Disable()
		checkBtn.Disable()

		// 将日志重定向到 logView，并在后台执行，避免阻塞 UI
		go func() {
			start := time.Now()

			// 日志聚合器：减少 UI 频繁刷新导致卡顿
			logCh := make(chan string, 1000)
			go func() {
				ticker := time.NewTicker(150 * time.Millisecond)
				defer ticker.Stop()
				var buffer strings.Builder
				last := ""
				for {
					select {
					case s, ok := <-logCh:
						if !ok {
							if buffer.Len() > 0 {
								_ = logBind.Set(last + buffer.String())
							}
							return
						}
						buffer.WriteString(s)
					case <-ticker.C:
						if buffer.Len() > 0 {
							last, _ = logBind.Get()
							_ = logBind.Set(last + buffer.String())
							buffer.Reset()
						}
					}
				}
			}()

			// 自定义 writer：将日志写入通道；满了即丢弃，避免阻塞
			writer := &uiLogWriter{appendFn: func(s string) {
				select {
				case logCh <- s:
				default:
				}
			}}
			// 记录原输出并重定向
			oldOut := log.Writer()
			log.SetOutput(writer)
			defer log.SetOutput(oldOut)
			defer close(logCh)

			// 构建可取消的上下文
			ctx, cancel := context.WithCancel(context.Background())
			// 将 cancel 赋值给停止按钮
			stopBtn.OnTapped = func() { cancel() }

			// 根据风格设置绘制参数
			var fontFile string
			_ = fontPath.Set("")
			// 若选择数码管风格，强制使用指定 DSEG14 字体
			const fixedDigitalFont = "/Users/yanchengtian/Workspace/Go/execute-tools/resource/fonts/desg/DSEG7-Modern/DSEG7Modern-Regular.ttf"
			if styleSelect.Selected == "数码管" || styleSelect.Selected == "数码管(TIFF)" {
				fontFile = fixedDigitalFont
			} else if ok, glyphs, _ := wm.CheckFontAvailable("dseg"); ok {
				fontFile = strings.TrimSpace(glyphs)
			}
			// 如果未来要内置字体，可以将字体文件放在 resources 并填其绝对路径到 fontFile
			var strokeColor string
			var strokeWidth int
			var kerning float64
			useTIFF := false

			// 根据日期格式选择确定 DateFormat
			var dateFormat string
			switch dateFormatSelect.Selected {
			case "2021-01-01":
				dateFormat = "dash"
			case "2021 01 01":
				dateFormat = "space"
			default: // "2021/01/01"
				dateFormat = "slash"
			}

			switch styleSelect.Selected { // 简单风格映射
			case "数码管":
				strokeColor = "rgba(0,0,0,0.65)"
				strokeWidth = 2
				kerning = 4
				dateFormat = "digital" // 数码管风格强制使用 digital 格式
			case "数码管(TIFF)":
				strokeColor = "rgba(0,0,0,0.65)"
				strokeWidth = 2
				kerning = 4
				useTIFF = true
				dateFormat = "digital" // 数码管风格强制使用 digital 格式
			default:
				strokeColor = ""
				strokeWidth = 0
				kerning = 0
				// 系统默认风格使用用户选择的日期格式
			}

			stats, err := wm.ProcessDir(wm.Options{
				SourceDir:              src,
				OutputDir:              out,
				Color:                  colorCSS,
				MarginPercent:          margin,
				FontSizePercentOfShort: fontPercent,
				Ctx:                    ctx,
				SkipExisting:           true,
				FontPath:               fontFile,
				StrokeColor:            strokeColor,
				StrokeWidth:            strokeWidth,
				Kerning:                kerning,
				UseTIFFOverlay:         useTIFF,
				DateFormat:             dateFormat,
				// 性能优化参数
				MaxConcurrency: 4,  // 限制并发数，避免系统负载过高
				BatchSize:      50, // 适中的批处理大小
				OnProgress: func(s wm.Stats, in string, outp string) {
					// 更新进度条（通过绑定，线程安全）
					if s.Total > 0 {
						_ = progressBind.Set(float64(s.Processed+s.Skipped+s.Failed) / float64(s.Total))
					}
					// 此处不再逐条追加日志，避免高并发下卡顿；成功/失败/跳过会通过 log.Printf 输出到上面的 writer
				},
			})

			duration := time.Since(start).Round(time.Second)
			// 仅用绑定更新状态文本；progress 隐藏的时机不重要
			if err != nil {
				if errors.Is(err, context.Canceled) {
					_ = statusBind.Set("已停止")
				} else {
					_ = statusBind.Set("处理失败")
				}
				_ = logBind.Set(fmt.Sprintf("%s\n错误: %v\n", func() string { s, _ := logBind.Get(); return s }(), err))
			} else {
				_ = statusBind.Set(fmt.Sprintf("完成：总计=%d, 成功=%d, 跳过=%d, 失败=%d, 用时=%s", stats.Total, stats.Processed, stats.Skipped, stats.Failed, duration))
			}
			fmt.Fprintln(os.Stderr, func() string { s, _ := statusBind.Get(); return s }())
			atomic.StoreInt32(&working, 0)
			// 所有 UI 控件状态更新必须在主线程执行
			fyne.Do(func() {
				stopBtn.Disable()
				runBtn.Enable()
				checkBtn.Enable()
				progress.Hide()
			})
		}()
	}

	checkBtn.OnTapped = func() {
		if err := wm.ValidateEnvironment(); err != nil {
			dialog.ShowError(err, w)
			return
		}
		// 检测 DSEG 字体是否可用（可选）
		ok, glyphs, err := wm.CheckFontAvailable("dseg")
		if err != nil {
			dialog.ShowError(err, w)
			return
		}
		msg := "依赖齐全：exiftool / ImageMagick"
		if ok {
			msg += "\n检测到 DSEG 字体，可用于数码管风格\n" + glyphs
		} else {
			msg += "\n未在 ImageMagick 中检测到 DSEG 字体（可忽略，默认字体仍可用）"
		}
		dialog.ShowInformation("依赖检查", msg, w)
	}

	form := &widget.Form{Items: []*widget.FormItem{
		{Text: "源目录", Widget: container.NewBorder(nil, nil, nil, chooseSrcBtn, srcEntry)},
		{Text: "输出目录", Widget: container.NewBorder(nil, nil, nil, chooseOutBtn, outEntry)},
		{Text: "颜色", Widget: colorRow},
		{Text: "日期格式", Widget: dateFormatSelect},
		{Text: "风格", Widget: container.NewHBox(styleSelect, previewBox)},
	}}

	btns := container.NewHBox(runBtn, checkBtn, stopBtn)
	center := container.NewVBox(form, btns)
	bottom := container.NewVBox(statusLabel, progress, logView)
	content := container.NewBorder(nil, bottom, nil, nil, center)
	w.SetContent(content)
	// 关闭窗口时清理临时预览文件
	w.SetOnClosed(func() {
		if previewOverlayPath != "" {
			_ = os.Remove(previewOverlayPath)
			previewOverlayPath = ""
		}
	})
	w.ShowAndRun()
}

// uiLogWriter 把日志写入 GUI 文本框
type uiLogWriter struct {
	mu       sync.Mutex
	appendFn func(string)
}

func (w *uiLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.appendFn != nil {
		w.appendFn(string(p))
	}
	return len(p), nil
}

// cssFromNRGBA 将颜色转为 ImageMagick 可识别的 CSS rgba(r,g,b,a) 字符串
func cssFromNRGBA(c color.NRGBA) string {
	alpha := float64(c.A) / 255.0
	return fmt.Sprintf("rgba(%d,%d,%d,%.2f)", c.R, c.G, c.B, alpha)
}

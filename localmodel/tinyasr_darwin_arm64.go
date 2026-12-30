//go:build tinyasr && cgo

package localmodel

func init() {
	const src = "https://huggingface.co/TelegramMessenger/TinyASR/resolve/0b8ad96c026b90e3d47e20fa2b3d7b0c87a68239/models/"
	m := Model{ID: IDTinyASR, Engine: EngineTinyASR, Label: "TinyASR", Multilingual: true,
		Files: []Model{
			{Filename: "tr-az.tzf", SizeBytes: 31313496, UnpackedBytes: 37020527, SHA256: "8c24de3262e4615cb0734a32be7ebf9e48eaddf60d9a9bfd4f95d16bb0691a78"},
			{Filename: "en-ru-uk.tzf", SizeBytes: 33400935, UnpackedBytes: 38257705, SHA256: "5215d4e6c90b9c119f1267862d83833ba5b6ea9c28c5df4ebefe4265e26f2f53"},
			{Filename: "tinylid.bin", SizeBytes: 3877996, UnpackedBytes: 4443098, SHA256: "40237963d6012b31ac8a62a3efe887f0a1a1a07ed6dd99bf0b3e48b739029876"},
			{Filename: "silero_vad.onnx", SizeBytes: 1936861, UnpackedBytes: 2204103, SHA256: "4f4fd094f7d05a852d037c5c190c91fd2c0b87047f4f788da63ad7322e7fbc13"},
		},
	}
	for i, f := range m.Files {
		m.Files[i].Source = src + f.Filename + ".gz"
		m.SizeBytes += f.SizeBytes
	}
	m.Filename = m.Files[0].Filename
	models = append(models, m)
}

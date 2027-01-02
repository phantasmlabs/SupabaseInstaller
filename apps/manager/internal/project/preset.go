package project

func ApplyPreset(preset Preset) Services {
	services := Services{
		Database:     true,
		Gateway:      true,
		Auth:         true,
		REST:         true,
		Studio:       true,
		PostgresMeta: true,
	}
	if preset == PresetStandard || preset == PresetFull {
		services.Realtime = true
		services.Storage = true
		services.Functions = true
		services.Supavisor = true
	}
	if preset == PresetFull {
		services.Imgproxy = true
		services.Logs = true
		services.Vector = true
	}
	return services
}

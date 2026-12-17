package chunker

func (d *Chunker) QuotaSource() string {
	if paths := d.configuredRemotePaths(); len(paths) == 1 {
		return paths[0]
	}
	return ""
}

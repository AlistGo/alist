package alias

func (d *Alias) QuotaSource() string {
	if len(d.pathMap) == 1 && len(d.pathMap[d.oneKey]) == 1 {
		return d.pathMap[d.oneKey][0]
	}
	return ""
}

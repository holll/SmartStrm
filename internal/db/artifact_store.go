package db

// Artifact records a file this program actually published. Existing, untracked
// files are not adopted: they may have been placed in the output tree by users.
type Artifact struct {
	Path           string
	SourceKey      string
	RemotePath     string
	Kind           string
	Checksum       string
	RemoteModified string
	Size           int64
}

const artifactSchema = `CREATE TABLE IF NOT EXISTS generated_artifacts (
	output_dir TEXT NOT NULL,
	path TEXT NOT NULL,
	source_key TEXT NOT NULL,
	remote_path TEXT NOT NULL,
	kind TEXT NOT NULL,
	checksum TEXT NOT NULL,
	remote_modified TEXT NOT NULL,
	size INTEGER NOT NULL,
	PRIMARY KEY(output_dir, path)
)`

func (d *DB) LoadArtifacts(outputDir string) (map[string]Artifact, error) {
	rows, err := d.conn.Query(`SELECT path, source_key, remote_path, kind, checksum, remote_modified, size FROM generated_artifacts WHERE output_dir=?`, outputDir)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]Artifact)
	for rows.Next() {
		var a Artifact
		if err := rows.Scan(&a.Path, &a.SourceKey, &a.RemotePath, &a.Kind, &a.Checksum, &a.RemoteModified, &a.Size); err != nil {
			return nil, err
		}
		out[a.Path] = a
	}
	return out, rows.Err()
}

func (d *DB) SaveArtifacts(outputDir string, items []Artifact) error {
	if len(items) == 0 {
		return nil
	}
	tx, err := d.conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO generated_artifacts(output_dir,path,source_key,remote_path,kind,checksum,remote_modified,size)
		VALUES (?,?,?,?,?,?,?,?) ON CONFLICT(output_dir,path) DO UPDATE SET source_key=excluded.source_key,
		remote_path=excluded.remote_path,kind=excluded.kind,checksum=excluded.checksum,
		remote_modified=excluded.remote_modified,size=excluded.size`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, a := range items {
		if _, err := stmt.Exec(outputDir, a.Path, a.SourceKey, a.RemotePath, a.Kind, a.Checksum, a.RemoteModified, a.Size); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *DB) DeleteArtifacts(outputDir string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	tx, err := d.conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`DELETE FROM generated_artifacts WHERE output_dir=? AND path=?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, path := range paths {
		if _, err := stmt.Exec(outputDir, path); err != nil {
			return err
		}
	}
	return tx.Commit()
}

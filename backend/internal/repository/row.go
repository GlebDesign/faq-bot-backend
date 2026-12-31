package repository

type rowScanner interface{ Scan(...any) error }

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

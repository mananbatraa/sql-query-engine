package sqedriver_test

import (
	"database/sql"
	"fmt"
	"log"

	_ "github.com/mananbatraa/sql-query-engine/sqedriver"
)

func Example() {
	db, err := sql.Open("sqe", ":memory:")
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	if _, err := db.Exec("CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL, age INTEGER)"); err != nil {
		log.Fatal(err)
	}
	for name, age := range map[string]int{"Ada": 36, "Grace": 45, "Alan": 41} {
		if _, err := db.Exec("INSERT INTO users (name, age) VALUES (?, ?)", name, age); err != nil {
			log.Fatal(err)
		}
	}
	rows, err := db.Query("SELECT name, age FROM users WHERE age > ? ORDER BY age LIMIT ?", 40, 10)
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var age int
		if err := rows.Scan(&name, &age); err != nil {
			log.Fatal(err)
		}
		fmt.Println(name, age)
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
	// Output:
	// Alan 41
	// Grace 45
}

// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOverlongNamesTheFirstFieldCventWouldRefuse(t *testing.T) {
	fits := NewContact{FirstName: strings.Repeat("a", 30), LastName: strings.Repeat("b", 50),
		Company: strings.Repeat("c", 100), Title: strings.Repeat("d", 100),
		WorkAddress: Address{Address1: strings.Repeat("e", 40), Address2: strings.Repeat("f", 40),
			City: strings.Repeat("g", 40), PostalCode: strings.Repeat("h", 25)},
		Email: strings.Repeat("x", 500), SourceID: strings.Repeat("y", 500)}
	assert.Empty(t, fits.Overlong(), "every field at its limit; email and source ID are not checked")

	for field, change := range map[string]func(*NewContact){
		"first_name":  func(c *NewContact) { c.FirstName += "a" },
		"last_name":   func(c *NewContact) { c.LastName += "b" },
		"company":     func(c *NewContact) { c.Company += "c" },
		"job_title":   func(c *NewContact) { c.Title += "d" },
		"address1":    func(c *NewContact) { c.WorkAddress.Address1 += "e" },
		"address2":    func(c *NewContact) { c.WorkAddress.Address2 += "f" },
		"city":        func(c *NewContact) { c.WorkAddress.City += "g" },
		"postal_code": func(c *NewContact) { c.WorkAddress.PostalCode += "h" },
	} {
		c := fits
		change(&c)
		assert.Equal(t, field, c.Overlong())
	}

	emoji := NewContact{FirstName: strings.Repeat("😀", 16)}
	assert.Equal(t, "first_name", emoji.Overlong(), "16 emoji are 32 UTF-16 units, as Cvent counts them")
}

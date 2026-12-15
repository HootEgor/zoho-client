package sql

import (
	"reflect"
	"testing"
	"zohoclient/entity"
	"zohoclient/internal/config"
)

func TestOtherRecipient(t *testing.T) {
	cols := &config.OtherRecipientFields{
		FlagField: "field30", NameField: "field31", PhoneField: "field36",
		YesValues: []string{"Так", "Yes"},
	}
	tests := []struct {
		name               string
		cols               *config.OtherRecipientFields
		flag, rname, phone string
		want               *entity.OtherRecipient
	}{
		{"block off", nil, "Так", "Пархоменко Ольга", "", nil},
		{"customer is the recipient", cols, "Ні", "", "", nil},
		{"flag empty (old orders)", cols, "", "Пархоменко Ольга", "", nil},
		{"another person, name only", cols, "Так", "  Пархоменко   Ольга ", "", &entity.OtherRecipient{Name: "Пархоменко Ольга"}},
		{"another person, english checkout", cols, "Yes", "Olha Parkhomenko", " +380671112233 ",
			&entity.OtherRecipient{Name: "Olha Parkhomenko", Phone: "+380671112233"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := otherRecipient(tt.cols, tt.flag, tt.rname, tt.phone); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("otherRecipient() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

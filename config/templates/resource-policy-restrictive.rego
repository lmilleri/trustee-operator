package policy
import rego.v1

default allow = false

allow if {
    not any_not_affirming
    count(input.submods) > 0

}

allow if {
    count(input.submods) > 0
    every _, submod in input.submods {
        object.get(submod, "ear_status", object.get(submod, "ear.status", "")) == "affirming"
    }
}
